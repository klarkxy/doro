package fsbackend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
)

// WriteFile writes data to rawPath atomically through HostCaps, PathGuard,
// Receipts, Approval, post-approval symlink re-verification, and FileDiff
// optimistic concurrency + baseline tracking.
func (b *Backend) WriteFile(ctx context.Context, rawPath string, data []byte, opts WriteFileOptions) error {
	return b.writeFile(ctx, false, "writeFile", rawPath, data, opts)
}

// WriteFileSync is the synchronous counterpart of WriteFile.
func (b *Backend) WriteFileSync(ctx context.Context, rawPath string, data []byte, opts WriteFileOptions) error {
	return b.writeFile(ctx, true, "writeFileSync", rawPath, data, opts)
}

// AppendFile appends data to rawPath atomically (when total size <= MaxFileBytes),
// preserving full diff and undo tracking.
func (b *Backend) AppendFile(ctx context.Context, rawPath string, data []byte, opts AppendFileOptions) error {
	flag := opts.Flag
	if flag == "" {
		flag = "a"
	}
	return b.writeFile(ctx, false, "appendFile", rawPath, data, WriteFileOptions{
		Flag:    flag,
		Mode:    opts.Mode,
		ModeSet: opts.ModeSet,
	})
}

// AppendFileSync is the synchronous counterpart of AppendFile.
func (b *Backend) AppendFileSync(ctx context.Context, rawPath string, data []byte, opts AppendFileOptions) error {
	flag := opts.Flag
	if flag == "" {
		flag = "a"
	}
	return b.writeFile(ctx, true, "appendFileSync", rawPath, data, WriteFileOptions{
		Flag:    flag,
		Mode:    opts.Mode,
		ModeSet: opts.ModeSet,
	})
}

func (b *Backend) writeFile(ctx context.Context, syncCall bool, syscallName, rawPath string, data []byte, opts WriteFileOptions) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, rawPath, "", receipts.KindFSWrite); err != nil {
		return err
	}

	var exclusive, appendMode bool
	switch opts.Flag {
	case "", "w":
	case "wx", "xw":
		exclusive = true
	case "a":
		appendMode = true
	case "ax", "xa":
		appendMode = true
		exclusive = true
	default:
		return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, rawPath), "", fmt.Sprintf("unsupported write flag %q", opts.Flag), nil)
	}

	if int64(len(data)) > b.maxFileBytes {
		return newFSError(CodeEFBIG, syscallName, b.redactText(ctx, rawPath), "", fmt.Sprintf("write payload %d exceeds maximum allowed %d bytes", len(data), b.maxFileBytes), ErrFileTooLarge)
	}

	resolveTarget := func() (string, string, []string, error) {
		if exclusive {
			// Exclusive create (wx/ax) MUST preserve leaf symlinks so a dangling
			// symlink fails closed with EEXIST instead of creating its target (#442 abdcbc089923).
			return b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
		}
		return b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	}

	absPath, displayPath, hops, err := resolveTarget()
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSWrite,
		Mutating:       true,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("%s bytes=%d flag=%s", syscallName, len(data), opts.Flag),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSWrite, absPath, syscallName, opts.Flag, filediff.VersionOf(data)),
	}, rh); err != nil {
		return err
	}

	// Post-approval TOCTOU re-verification: reject canonical target changes.
	approvedAbs := absPath
	reAbs, reDisp, reHops, err := resolveTarget()
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(approvedAbs, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during write", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	// Serialize read-check-git-commit-record mutations per canonical path (#442 bde726eaa133 / #443 44d3e9e0f93a).
	unlock := b.lockPaths(approvedAbs)
	defer unlock()

	// Coordinate cross-task / parent-vs-subagent same-file writes (#457).
	var writeLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		writeLease, wgErr = wg.BeginWrite(owner, approvedAbs, safeDisplay, "")
		if wgErr != nil {
			mapped := mapOSError(wgErr, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
		defer writeLease.Release()
	}

	parentDir := filepath.Dir(approvedAbs)
	if b.guard.Confined() {
		if _, ok := b.guard.MatchRoot(parentDir); !ok {
			esc := newFSError(CodeEACCES, syscallName, safeDisplay, "", "parent directory escapes workspace", pathguard.ErrPathGuardDenied)
			rh.MarkDenied("path_guard", esc.Error())
			return esc
		}
	}
	if pInfo, pErr := os.Stat(parentDir); pErr != nil {
		mapped := mapOSError(pErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "not_found"), mapped.Error(), nil)
		return mapped
	} else if !pInfo.IsDir() {
		notDir := newFSError(CodeENOTDIR, syscallName, safeDisplay, "", "parent path is not a directory", nil)
		rh.MarkFailed("not_dir", notDir.Error(), nil)
		return notDir
	}

	var (
		existingRaw       []byte
		existingInfo      fs.FileInfo
		existed           bool
		existingOversized bool
		existingVer       string
		perm              = opts.Mode.Perm()
	)
	if !opts.ModeSet && perm == 0 {
		perm = 0o644
	}
	statTarget := os.Stat
	if exclusive {
		statTarget = os.Lstat
	}
	if info, statErr := statTarget(approvedAbs); statErr == nil {
		if exclusive {
			existErr := newFSError(CodeEEXIST, syscallName, safeDisplay, "", "file already exists", fs.ErrExist)
			rh.MarkFailed("already_exists", existErr.Error(), nil)
			return existErr
		}
		if info.IsDir() {
			dirErr := newFSError(CodeEISDIR, syscallName, safeDisplay, "", "cannot overwrite directory with a file", nil)
			rh.MarkFailed("is_dir", dirErr.Error(), nil)
			return dirErr
		}
		if !info.Mode().IsRegular() {
			nrErr := newFSError(CodeEINVAL, syscallName, safeDisplay, "", "cannot write to non-regular file", nil)
			rh.MarkFailed("invalid_argument", nrErr.Error(), nil)
			return nrErr
		}
		existed = true
		existingInfo = info
		perm = info.Mode().Perm()
		if info.Size() <= b.maxFileBytes {
			raw, _, rErr := readRegularFileBounded(approvedAbs, b.maxFileBytes)
			if rErr != nil {
				if errors.Is(rErr, errFileExceededLimit) {
					if appendMode {
						bigErr := newFSError(CodeEFBIG, syscallName, safeDisplay, "", fmt.Sprintf("existing file exceeds maximum allowed %d bytes for governed append", b.maxFileBytes), ErrFileTooLarge)
						rh.MarkFailed("file_too_large", bigErr.Error(), nil)
						return bigErr
					}
					existingOversized = true
					ver, vErr := computeStreamedFileVersion(approvedAbs)
					if vErr != nil {
						mapped := mapOSError(vErr, syscallName, safeDisplay, "")
						rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
						return mapped
					}
					existingVer = ver
				} else if errors.Is(rErr, errNonRegularFile) {
					nrErr := newFSError(CodeEINVAL, syscallName, safeDisplay, "", "cannot write to non-regular file", nil)
					rh.MarkFailed("invalid_argument", nrErr.Error(), nil)
					return nrErr
				} else {
					mapped := mapOSError(rErr, syscallName, safeDisplay, "")
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
			} else {
				existingRaw = raw
				existingVer = filediff.VersionOf(raw)
			}
		} else {
			if appendMode {
				bigErr := newFSError(CodeEFBIG, syscallName, safeDisplay, "", fmt.Sprintf("existing file size %d exceeds maximum allowed %d bytes for governed append", info.Size(), b.maxFileBytes), ErrFileTooLarge)
				rh.MarkFailed("file_too_large", bigErr.Error(), nil)
				return bigErr
			}
			existingOversized = true
			ver, vErr := computeStreamedFileVersion(approvedAbs)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			existingVer = ver
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		mapped := mapOSError(statErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	// Implicit optimistic concurrency check: if this task previously read or wrote
	// the file and an external actor modified it on disk, refuse to silently overwrite!
	tracker := b.activeTracker(ctx)
	if existingOversized {
		if err := tracker.CheckPreconditionVersion(approvedAbs, "", existingVer); err != nil {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
	} else {
		if err := tracker.CheckPrecondition(approvedAbs, "", existingRaw, existed); err != nil {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
	}

	var finalBytes []byte
	if appendMode && existed {
		if int64(len(existingRaw))+int64(len(data)) > b.maxFileBytes {
			bigErr := newFSError(CodeEFBIG, syscallName, safeDisplay, "", fmt.Sprintf("appended file size %d exceeds maximum allowed %d bytes", int64(len(existingRaw))+int64(len(data)), b.maxFileBytes), ErrFileTooLarge)
			rh.MarkFailed("file_too_large", bigErr.Error(), nil)
			return bigErr
		}
		finalBytes = make([]byte, 0, len(existingRaw)+len(data))
		finalBytes = append(finalBytes, existingRaw...)
		finalBytes = append(finalBytes, data...)
	} else {
		finalBytes = data
		if opts.IsText && existed && len(existingRaw) > 0 && !filediff.IsBinary(existingRaw) && !filediff.IsBinary(data) {
			meta := filediff.DetectTextMeta(existingRaw)
			if meta.HasBOM || meta.LineEnding == "\r\n" {
				finalBytes = filediff.RestoreLineEndings(strings.TrimPrefix(string(data), "\ufeff"), meta)
			}
		}
	}
	if int64(len(finalBytes)) > b.maxFileBytes {
		bigErr := newFSError(CodeEFBIG, syscallName, safeDisplay, "", fmt.Sprintf("final write payload %d exceeds maximum allowed %d bytes", len(finalBytes), b.maxFileBytes), ErrFileTooLarge)
		rh.MarkFailed("file_too_large", bigErr.Error(), nil)
		return bigErr
	}

	changeType := "created"
	if existed {
		changeType = "modified"
	}
	newVer := filediff.VersionOf(finalBytes)

	var gitState filediff.GitState
	if tracker != nil {
		gitState = b.detectGitState(ctx, approvedAbs)
	}
	if ctx != nil && ctx.Err() != nil {
		rh.MarkFailed("canceled", "context canceled before write", nil)
		return ctx.Err()
	}

	// Re-verify parent, target, existence, identity, and disk version AFTER git
	// detection and right before mutating disk so external edits cannot be clobbered.
	reAbs2, reDisp2, reHops2, err := resolveTarget()
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, reAbs2, reDisp2, reHops2); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(approvedAbs, reAbs2) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed before write", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}
	if curInfo, curErr := statTarget(approvedAbs); curErr == nil {
		if !existed {
			if exclusive {
				existErr := newFSError(CodeEEXIST, syscallName, safeDisplay, "", "file already exists", fs.ErrExist)
				rh.MarkFailed("already_exists", existErr.Error(), nil)
				return existErr
			}
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "file created externally before write", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
		if curInfo.IsDir() || !curInfo.Mode().IsRegular() || !os.SameFile(existingInfo, curInfo) {
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target file changed before write", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
		var curVer string
		if existingOversized {
			v, vErr := computeStreamedFileVersion(approvedAbs)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curVer = v
		} else {
			curRaw, _, rErr := readRegularFileBounded(approvedAbs, b.maxFileBytes)
			if rErr != nil {
				if errors.Is(rErr, errFileExceededLimit) {
					conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target file changed before write", filediff.ErrConcurrentModification)
					rh.MarkFailed("conflict", conflict.Error(), nil)
					return conflict
				}
				mapped := mapOSError(rErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curVer = filediff.VersionOf(curRaw)
		}
		if curVer != existingVer {
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "file changed on disk before write", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
		perm = curInfo.Mode().Perm()
	} else if errors.Is(curErr, fs.ErrNotExist) {
		if existed {
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "file deleted externally before write", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
	} else {
		mapped := mapOSError(curErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	if tracker != nil {
		if existingOversized {
			tracker.CaptureBaselineWithoutSnapshot(approvedAbs, safeDisplay, existingVer, perm, gitState)
		} else {
			tracker.CaptureBaselineOnce(approvedAbs, safeDisplay, existingRaw, perm, existed, gitState)
		}
	}

	rh.MarkStarted(nil)
	var writeErr error
	if exclusive {
		writeErr = writeFileExclusive(ctx, approvedAbs, finalBytes, perm)
	} else {
		writeErr = filediff.WriteFileAtomic(ctx, approvedAbs, finalBytes, perm)
	}
	if writeErr != nil {
		if tracker != nil {
			tracker.DiscardPendingBaseline(approvedAbs)
		}
		if ctx != nil && ctx.Err() != nil {
			rh.MarkFailed("canceled", "context canceled during write", nil)
			return ctx.Err()
		}
		mapped := mapOSError(writeErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	var diffStat *receipts.DiffStat
	if tracker != nil {
		var oldForMutation []byte
		if !existingOversized {
			oldForMutation = existingRaw
		}
		fd := tracker.RecordMutation(approvedAbs, safeDisplay, changeType, oldForMutation, finalBytes, newVer)
		diffStat = &receipts.DiffStat{
			ChangeType: fd.ChangeType,
			Additions:  fd.Additions,
			Deletions:  fd.Deletions,
			Binary:     fd.Binary,
			Version:    fd.NewVersion,
			DiffID:     fd.ID,
		}
	} else {
		diffStat = &receipts.DiffStat{ChangeType: changeType, Version: newVer}
	}
	if writeLease != nil {
		writeLease.Commit(newVer, changeType)
	}
	rh.MarkCompleted(diffStat, nil)
	return nil
}

func writeFileExclusive(ctx context.Context, absPath string, data []byte, perm fs.FileMode) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(absPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, wErr := f.Write(data)
	sErr := f.Sync()
	cErr := f.Close()
	if wErr != nil {
		_ = os.Remove(absPath)
		return wErr
	}
	if sErr != nil {
		_ = os.Remove(absPath)
		return sErr
	}
	if cErr != nil {
		_ = os.Remove(absPath)
		return cErr
	}
	return nil
}

// Unlink removes a single file or symbolic link (never following the link target).
func (b *Backend) Unlink(ctx context.Context, rawPath string) error {
	return b.unlinkOp(ctx, false, "unlink", rawPath)
}

// UnlinkSync is the synchronous counterpart of Unlink.
func (b *Backend) UnlinkSync(ctx context.Context, rawPath string) error {
	return b.unlinkOp(ctx, true, "unlinkSync", rawPath)
}

func (b *Backend) unlinkOp(ctx context.Context, syncCall bool, syscallName, rawPath string) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, rawPath, "", receipts.KindFSRemove); err != nil {
		return err
	}

	absPath, displayPath, hops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safeDisplay)
	if err := b.guard.CheckUnlinkTarget(absPath, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSDelete,
		Mutating:       true,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSDelete, absPath, syscallName),
	}, rh); err != nil {
		return err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during unlink", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	unlock := b.lockPaths(absPath)
	defer unlock()

	// Coordinate cross-task / parent-vs-subagent unlink conflicts & side effects (#463).
	var unlinkLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		unlinkLease, wgErr = wg.BeginWrite(owner, absPath, safeDisplay, "")
		if wgErr != nil {
			mapped := mapOSError(wgErr, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
		defer unlinkLease.Release()
	}

	info, lstatErr := os.Lstat(absPath)
	if lstatErr != nil {
		mapped := mapOSError(lstatErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if info.IsDir() {
		dirErr := newFSError(CodeEISDIR, syscallName, safeDisplay, "", "illegal operation on a directory", nil)
		rh.MarkFailed("is_dir", dirErr.Error(), nil)
		return dirErr
	}

	tracker := b.activeTracker(ctx)
	var (
		oldRaw       []byte
		oldOversized bool
		oldVer       string
		gitState     filediff.GitState
	)
	isRegular := info.Mode().IsRegular()
	if isRegular && tracker != nil {
		if info.Size() <= b.maxFileBytes {
			raw, rErr := os.ReadFile(absPath)
			if rErr != nil {
				mapped := mapOSError(rErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			oldRaw = raw
			oldVer = filediff.VersionOf(raw)
			if err := tracker.CheckPrecondition(absPath, "", oldRaw, true); err != nil {
				mapped := mapOSError(err, syscallName, safeDisplay, "")
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
		} else {
			ver, vErr := computeStreamedFileVersion(absPath)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			if err := tracker.CheckPreconditionVersion(absPath, "", ver); err != nil {
				mapped := mapOSError(err, syscallName, safeDisplay, "")
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			oldOversized = true
			oldVer = ver
		}
		gitState = b.detectGitState(ctx, absPath)
	}
	if ctx.Err() != nil {
		rh.MarkFailed("canceled", "context canceled before unlink", nil)
		return ctx.Err()
	}

	// Re-verify identity & version right before removing so external modifications
	// occurring during git state detection are never silently deleted.
	curInfo, curErr := os.Lstat(absPath)
	if curErr != nil {
		mapped := mapOSError(curErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if curInfo.IsDir() || !os.SameFile(info, curInfo) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target file identity changed before unlink", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}
	if isRegular && tracker != nil {
		var curVer string
		if oldOversized {
			v, vErr := computeStreamedFileVersion(absPath)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curVer = v
		} else {
			curRaw, rErr := os.ReadFile(absPath)
			if rErr != nil {
				mapped := mapOSError(rErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curVer = filediff.VersionOf(curRaw)
		}
		if curVer != oldVer {
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "file changed on disk before unlink", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
		if oldOversized {
			tracker.CaptureBaselineWithoutSnapshot(absPath, safeDisplay, oldVer, curInfo.Mode().Perm(), gitState)
		} else {
			tracker.CaptureBaselineOnce(absPath, safeDisplay, oldRaw, curInfo.Mode().Perm(), true, gitState)
		}
	}

	rh.MarkStarted(nil)
	if err := os.Remove(absPath); err != nil {
		if isRegular && tracker != nil {
			tracker.DiscardPendingBaseline(absPath)
		}
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	var diffStat *receipts.DiffStat
	if isRegular && tracker != nil {
		fd := tracker.RecordMutation(absPath, safeDisplay, "deleted", oldRaw, nil, "")
		diffStat = &receipts.DiffStat{
			ChangeType: fd.ChangeType,
			Additions:  fd.Additions,
			Deletions:  fd.Deletions,
			Binary:     fd.Binary,
			DiffID:     fd.ID,
		}
	}
	if unlinkLease != nil {
		unlinkLease.Commit("missing", "deleted")
	}
	rh.MarkCompleted(diffStat, nil)
	return nil
}

// Rm removes files or directories (with Force and Recursive support).
// Recursive removal never follows symlinks, validates every entry under
// PathGuard, and captures regular-file baselines up to MaxBatchFiles/MaxBatchBytes.
func (b *Backend) Rm(ctx context.Context, rawPath string, opts RmOptions) error {
	return b.rmOp(ctx, false, "rm", rawPath, opts, false)
}

// RmSync is the synchronous counterpart of Rm.
func (b *Backend) RmSync(ctx context.Context, rawPath string, opts RmOptions) error {
	return b.rmOp(ctx, true, "rmSync", rawPath, opts, false)
}

func (b *Backend) rmOp(ctx context.Context, syncCall bool, syscallName, rawPath string, opts RmOptions, dirsOnly bool) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, rawPath, "", receipts.KindFSRemove); err != nil {
		return err
	}

	absPath, displayPath, hops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)

	// Enforce PathGuard and Approval BEFORE probing os.Lstat or returning EISDIR
	// so protected or unapproved targets never leak existence or directory type.
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safeDisplay)
	if err := b.guard.CheckUnlinkTarget(absPath, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	if opts.Recursive {
		if preInfo, lErr := os.Lstat(absPath); lErr == nil && preInfo.IsDir() {
			if err := b.guard.CheckRemoveTree(ctx, absPath); err != nil {
				mapped := mapOSError(err, syscallName, safeDisplay, "")
				rh.MarkDenied("path_guard", mapped.Error())
				return mapped
			}
		}
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSDelete,
		Mutating:       true,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("%s recursive=%t force=%t", syscallName, opts.Recursive, opts.Force),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSDelete, absPath, syscallName, fmt.Sprintf("recursive=%t", opts.Recursive), fmt.Sprintf("force=%t", opts.Force)),
	}, rh); err != nil {
		return err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckUnlinkTarget(reAbs, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during rm", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	unlock := b.lockPaths(absPath)
	defer unlock()

	info, lstatErr := os.Lstat(absPath)
	if lstatErr != nil {
		if errors.Is(lstatErr, fs.ErrNotExist) && opts.Force {
			rh.MarkCompleted(nil, nil)
			return nil
		}
		mapped := mapOSError(lstatErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	if !info.IsDir() {
		if dirsOnly {
			// rmdir({recursive: true}) MUST refuse deleting non-directory targets (#442 ae4d780925ab).
			notDir := newFSError(CodeENOTDIR, syscallName, safeDisplay, "", "not a directory", nil)
			rh.MarkFailed("not_dir", notDir.Error(), nil)
			return notDir
		}
		var rmLease *approval.WriteLease
		if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
			var wgErr error
			rmLease, wgErr = wg.BeginWrite(owner, absPath, safeDisplay, "")
			if wgErr != nil {
				mapped := mapOSError(wgErr, syscallName, safeDisplay, "")
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			defer rmLease.Release()
		}
		tracker := b.activeTracker(ctx)
		var (
			oldRaw       []byte
			oldOversized bool
			oldVer       string
			gitState     filediff.GitState
		)
		isRegular := info.Mode().IsRegular()
		if isRegular && tracker != nil {
			if info.Size() <= b.maxFileBytes {
				raw, rErr := os.ReadFile(absPath)
				if rErr != nil {
					mapped := mapOSError(rErr, syscallName, safeDisplay, "")
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				oldRaw = raw
				oldVer = filediff.VersionOf(raw)
				if err := tracker.CheckPrecondition(absPath, "", oldRaw, true); err != nil {
					mapped := mapOSError(err, syscallName, safeDisplay, "")
					rh.MarkFailed("conflict", mapped.Error(), nil)
					return mapped
				}
			} else {
				ver, vErr := computeStreamedFileVersion(absPath)
				if vErr != nil {
					mapped := mapOSError(vErr, syscallName, safeDisplay, "")
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				if err := tracker.CheckPreconditionVersion(absPath, "", ver); err != nil {
					mapped := mapOSError(err, syscallName, safeDisplay, "")
					rh.MarkFailed("conflict", mapped.Error(), nil)
					return mapped
				}
				oldOversized = true
				oldVer = ver
			}
			gitState = b.detectGitState(ctx, absPath)
		}
		if ctx.Err() != nil {
			rh.MarkFailed("canceled", "context canceled before rm", nil)
			return ctx.Err()
		}
		curInfo, curErr := os.Lstat(absPath)
		if curErr != nil {
			mapped := mapOSError(curErr, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
		if curInfo.IsDir() || !os.SameFile(info, curInfo) {
			conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target file changed before rm", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
		if isRegular && tracker != nil {
			var curVer string
			if oldOversized {
				v, vErr := computeStreamedFileVersion(absPath)
				if vErr != nil {
					mapped := mapOSError(vErr, syscallName, safeDisplay, "")
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				curVer = v
			} else {
				curRaw, rErr := os.ReadFile(absPath)
				if rErr != nil {
					mapped := mapOSError(rErr, syscallName, safeDisplay, "")
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				curVer = filediff.VersionOf(curRaw)
			}
			if curVer != oldVer {
				conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "file changed on disk before rm", filediff.ErrConcurrentModification)
				rh.MarkFailed("conflict", conflict.Error(), nil)
				return conflict
			}
			if oldOversized {
				tracker.CaptureBaselineWithoutSnapshot(absPath, safeDisplay, oldVer, curInfo.Mode().Perm(), gitState)
			} else {
				tracker.CaptureBaselineOnce(absPath, safeDisplay, oldRaw, curInfo.Mode().Perm(), true, gitState)
			}
		}
		rh.MarkStarted(nil)
		if err := os.Remove(absPath); err != nil {
			if isRegular && tracker != nil {
				tracker.DiscardPendingBaseline(absPath)
			}
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
		var diffStat *receipts.DiffStat
		if isRegular && tracker != nil {
			fd := tracker.RecordMutation(absPath, safeDisplay, "deleted", oldRaw, nil, "")
			diffStat = &receipts.DiffStat{
				ChangeType: fd.ChangeType,
				Additions:  fd.Additions,
				Deletions:  fd.Deletions,
				Binary:     fd.Binary,
				DiffID:     fd.ID,
			}
		}
		if rmLease != nil {
			rmLease.Commit("missing", "deleted")
		}
		rh.MarkCompleted(diffStat, nil)
		return nil
	}

	if !opts.Recursive {
		dirErr := newFSError(CodeEISDIR, syscallName, safeDisplay, "", "cannot remove directory without recursive: true", nil)
		rh.MarkFailed("is_dir", dirErr.Error(), nil)
		return dirErr
	}
	// Re-run CheckRemoveTree post-approval to close TOCTOU swaps inside the directory.
	if err := b.guard.CheckRemoveTree(ctx, absPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}

	// Open an OS-confined directory handle (*os.Root) so parent symlink swaps
	// during enumeration or deletion can NEVER escape absPath (#442 5ca3519ee55e).
	root, err := os.OpenRoot(absPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	rootClosed := false
	closeRoot := func() {
		if !rootClosed {
			rootClosed = true
			_ = root.Close()
		}
	}
	defer closeRoot()

	// Verify the opened root handle matches the approved directory identity.
	if rootStat, sErr := root.Stat("."); sErr != nil || !rootStat.IsDir() || !os.SameFile(info, rootStat) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target directory changed before recursive rm", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	// Enumerate tree strictly through *os.Root without following symlinks so we
	// capture verified file versions & identities BEFORE removing anything.
	type rmFile struct {
		rel       string
		abs       string
		disp      string
		linfo     fs.FileInfo
		raw       []byte
		ver       string
		oversized bool
		perm      fs.FileMode
	}
	type rmNonFile struct {
		rel  string
		disp string
	}
	type rmDir struct {
		rel  string
		abs  string
		perm fs.FileMode
	}
	var (
		files            []rmFile
		nonFileEntries   []rmNonFile
		subDirs          []rmDir // relative paths inside root (excluding ".")
		snapBytes        int64
		snapshotOverflow bool
		cwd              = b.activeCWD(ctx)
		tracker          = b.activeTracker(ctx)
	)
	var walkRoot func(relDir string) error
	walkRoot = func(relDir string) error {
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		dirF, err := root.Open(relDir)
		if err != nil {
			return err
		}
		entries, err := dirF.ReadDir(-1)
		_ = dirF.Close()
		if err != nil {
			return err
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int {
			return strings.Compare(a.Name(), b.Name())
		})
		for _, ent := range entries {
			if ctx != nil {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
			}
			childRel := ent.Name()
			if relDir != "." {
				childRel = path.Join(relDir, ent.Name())
			}
			childAbs := filepath.Join(absPath, filepath.FromSlash(childRel))
			dispCur := b.redactText(ctx, b.guard.DisplayPath(childAbs, cwd))
			if err := b.guard.CheckOperation(pathguard.PathOpRemove, dispCur, childAbs, dispCur); err != nil {
				return err
			}
			linfo, err := root.Lstat(childRel)
			if err != nil {
				return err
			}
			if linfo.IsDir() {
				subDirs = append(subDirs, rmDir{rel: childRel, abs: childAbs, perm: linfo.Mode().Perm()})
				if err := walkRoot(childRel); err != nil {
					return err
				}
				continue
			}
			if !linfo.Mode().IsRegular() {
				nonFileEntries = append(nonFileEntries, rmNonFile{rel: childRel, disp: dispCur})
				continue
			}
			rf := rmFile{rel: childRel, abs: childAbs, disp: dispCur, linfo: linfo, perm: linfo.Mode().Perm()}
			f, err := root.Open(childRel)
			if err != nil {
				return err
			}
			if linfo.Size() <= b.maxFileBytes && len(files) < b.maxBatchFiles && snapBytes+linfo.Size() <= b.maxBatchBytes {
				raw, rErr := io.ReadAll(io.LimitReader(f, b.maxFileBytes+1))
				_ = f.Close()
				if rErr != nil {
					return rErr
				}
				if int64(len(raw)) > b.maxFileBytes {
					snapshotOverflow = true
					rf.oversized = true
					f2, oErr := root.Open(childRel)
					if oErr != nil {
						return oErr
					}
					ver, vErr := computeStreamedFileVersionReader(f2)
					_ = f2.Close()
					if vErr != nil {
						return vErr
					}
					rf.ver = ver
					if tracker != nil {
						if err := tracker.CheckPreconditionVersion(childAbs, "", ver); err != nil {
							return err
						}
					}
				} else {
					rf.ver = filediff.VersionOf(raw)
					if tracker != nil {
						if err := tracker.CheckPrecondition(childAbs, "", raw, true); err != nil {
							return err
						}
						rf.raw = raw
						snapBytes += int64(len(raw))
					}
				}
			} else {
				snapshotOverflow = true
				rf.oversized = true
				ver, vErr := computeStreamedFileVersionReader(f)
				_ = f.Close()
				if vErr != nil {
					return vErr
				}
				rf.ver = ver
				if tracker != nil {
					if err := tracker.CheckPreconditionVersion(childAbs, "", ver); err != nil {
						return err
					}
				}
			}
			files = append(files, rf)
		}
		return nil
	}
	if walkErr := walkRoot("."); walkErr != nil {
		if ctx != nil && ctx.Err() != nil {
			rh.MarkFailed("canceled", "context canceled during recursive rm walk", nil)
			return ctx.Err()
		}
		mapped := mapOSError(walkErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	// Acquire WriteGuard leases across all regular files (and root dir) BEFORE
	// removing any entry so recursive delete participates in cross-task conflict
	// detection and side-effect recording without partial clobbers (#463).
	var (
		rootRmLease *approval.WriteLease
		fileLeases  []*approval.WriteLease
	)
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		rootRmLease, wgErr = wg.BeginWrite(owner, absPath, safeDisplay, "")
		if wgErr != nil {
			mapped := mapOSError(wgErr, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
		defer rootRmLease.Release()
		fileLeases = make([]*approval.WriteLease, len(files))
		defer func() {
			for _, l := range fileLeases {
				if l != nil {
					l.Release()
				}
			}
		}()
		for i, rf := range files {
			lease, lErr := wg.BeginWrite(owner, rf.abs, rf.disp, "")
			if lErr != nil {
				mapped := mapOSError(lErr, syscallName, rf.disp, "")
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			fileLeases[i] = lease
		}
	}

	rh.MarkStarted(nil)
	type deletedRec struct {
		disp   string
		diffID string
	}
	var deletedRecords []deletedRec
	recordPartialDeletedReceipts := func() {
		rc := receipts.FromContext(ctx)
		if rc == nil || len(deletedRecords) == 0 {
			return
		}
		for _, dr := range deletedRecords {
			sub := rc.Attempt(receipts.KindFSRemove, true, dr.disp)
			sub.MarkStarted(nil)
			sub.MarkCompleted(&receipts.DiffStat{
				ChangeType: "deleted",
				DiffID:     dr.diffID,
			}, nil)
		}
	}
	failPartial := func(err error, targetDisp string) error {
		mapped := mapOSError(err, syscallName, targetDisp, "")
		recordPartialDeletedReceipts()
		brief := mapped.Error()
		if len(deletedRecords) > 0 {
			brief = fmt.Sprintf("%s (partial deletion: %d entry(s) already removed)", brief, len(deletedRecords))
		}
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), brief, nil)
		return mapped
	}

	for i, rf := range files {
		if ctx != nil && ctx.Err() != nil {
			recordPartialDeletedReceipts()
			brief := "context canceled during recursive rm"
			if len(deletedRecords) > 0 {
				brief = fmt.Sprintf("%s (partial deletion: %d entry(s) already removed)", brief, len(deletedRecords))
			}
			rh.MarkFailed("canceled", brief, nil)
			return ctx.Err()
		}
		var gitState filediff.GitState
		if tracker != nil {
			gitState = b.detectGitState(ctx, rf.abs)
		}

		// Re-verify identity & content version strictly through *os.Root right
		// before removing so mid-removal external edits are never lost (#442 cacf3c104d75).
		curInfo, lErr := root.Lstat(rf.rel)
		if lErr != nil {
			return failPartial(lErr, rf.disp)
		}
		if !curInfo.Mode().IsRegular() || !os.SameFile(rf.linfo, curInfo) {
			return failPartial(newFSError(CodeConflict, syscallName, rf.disp, "", "file changed or replaced during recursive rm", filediff.ErrConcurrentModification), rf.disp)
		}
		curF, oErr := root.Open(rf.rel)
		if oErr != nil {
			return failPartial(oErr, rf.disp)
		}
		var curVer string
		var vErr error
		if rf.oversized {
			curVer, vErr = computeStreamedFileVersionReader(curF)
		} else {
			curRaw, rErr := io.ReadAll(io.LimitReader(curF, b.maxFileBytes+1))
			if rErr != nil {
				vErr = rErr
			} else if int64(len(curRaw)) > b.maxFileBytes {
				curVer = "oversized_changed"
			} else {
				curVer = filediff.VersionOf(curRaw)
			}
		}
		_ = curF.Close()
		if vErr != nil {
			return failPartial(vErr, rf.disp)
		}
		if curVer != rf.ver {
			return failPartial(newFSError(CodeConflict, syscallName, rf.disp, "", "file modified externally during recursive rm", filediff.ErrConcurrentModification), rf.disp)
		}

		if tracker != nil {
			if rf.oversized {
				tracker.CaptureBaselineWithoutSnapshot(rf.abs, rf.disp, rf.ver, curInfo.Mode().Perm(), gitState)
			} else {
				tracker.CaptureBaselineOnce(rf.abs, rf.disp, rf.raw, curInfo.Mode().Perm(), true, gitState)
			}
		}
		if err := root.Remove(rf.rel); err != nil {
			if tracker != nil {
				tracker.DiscardPendingBaseline(rf.abs)
			}
			return failPartial(err, rf.disp)
		}
		var diffID string
		if tracker != nil {
			var oldForMutation []byte
			if !rf.oversized {
				oldForMutation = rf.raw
			}
			fd := tracker.RecordMutation(rf.abs, rf.disp, "deleted", oldForMutation, nil, "")
			diffID = fd.ID
		}
		if i < len(fileLeases) && fileLeases[i] != nil {
			fileLeases[i].Commit("missing", "deleted")
		}
		deletedRecords = append(deletedRecords, deletedRec{disp: rf.disp, diffID: diffID})
	}
	for _, nf := range nonFileEntries {
		if linfo, lErr := root.Lstat(nf.rel); lErr == nil && linfo.IsDir() {
			return failPartial(newFSError(CodeConflict, syscallName, nf.disp, "", "non-file entry replaced by directory during recursive rm", filediff.ErrConcurrentModification), nf.disp)
		}
		if err := root.Remove(nf.rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return failPartial(err, nf.disp)
		}
		deletedRecords = append(deletedRecords, deletedRec{disp: nf.disp})
	}
	// Remove subdirectories bottom-up strictly through *os.Root and record each
	// task-removed directory with its original mode for anchored undo (#542).
	for i := len(subDirs) - 1; i >= 0; i-- {
		sd := subDirs[i]
		if err := root.Remove(sd.rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return failPartial(err, safeDisplay)
		}
		if tracker != nil {
			tracker.RecordRemovedDir(sd.abs, sd.perm)
		}
	}
	// Close root handle before removing absPath itself (required on Windows),
	// re-verifying leaf identity before os.Remove(absPath).
	closeRoot()
	reAbsFinal, _, _, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil || !sameResolvedPath(absPath, reAbsFinal) {
		return failPartial(newFSError(CodeConflict, syscallName, safeDisplay, "", "target directory changed before final removal", filediff.ErrConcurrentModification), safeDisplay)
	}
	curRootInfo, lErr := os.Lstat(absPath)
	if lErr != nil || !curRootInfo.IsDir() || !os.SameFile(info, curRootInfo) {
		return failPartial(newFSError(CodeConflict, syscallName, safeDisplay, "", "target directory identity changed before final removal", filediff.ErrConcurrentModification), safeDisplay)
	}
	if err := os.Remove(absPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return failPartial(err, safeDisplay)
	}
	if tracker != nil {
		tracker.RecordRemovedDir(absPath, curRootInfo.Mode().Perm())
	}
	if rootRmLease != nil {
		rootRmLease.Commit("missing", "deleted")
	}

	diffStat := &receipts.DiffStat{ChangeType: "deleted"}
	if snapshotOverflow {
		// Honestly mark receipt metadata when recursive rm exceeded undo snapshot budget.
		diffStat.ChangeType = "deleted_partial_snapshot"
	}
	rh.MarkCompleted(diffStat, nil)
	return nil
}

// Mkdir creates a directory (or hierarchy when Recursive is true), validating
// every created segment against PathGuard.
func (b *Backend) Mkdir(ctx context.Context, rawPath string, opts MkdirOptions) (string, error) {
	return b.mkdirOp(ctx, false, "mkdir", rawPath, opts)
}

// MkdirSync is the synchronous counterpart of Mkdir.
func (b *Backend) MkdirSync(ctx context.Context, rawPath string, opts MkdirOptions) (string, error) {
	return b.mkdirOp(ctx, true, "mkdirSync", rawPath, opts)
}

func (b *Backend) mkdirOp(ctx context.Context, syncCall bool, syscallName, rawPath string, opts MkdirOptions) (string, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return "", err
	}
	if err := b.checkCapWrite(ctx, syscallName, rawPath, "", receipts.KindFSWrite); err != nil {
		return "", err
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return "", mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return "", mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSWrite,
		Mutating:       true,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("%s recursive=%t", syscallName, opts.Recursive),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSWrite, absPath, syscallName, fmt.Sprintf("recursive=%t", opts.Recursive)),
	}, rh); err != nil {
		return "", err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return "", mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target path changed during mkdir", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return "", conflict
	}

	perm := opts.Mode.Perm()
	if !opts.ModeSet && perm == 0 {
		perm = 0o755
	}

	rh.MarkStarted(nil)
	if !opts.Recursive {
		if err := os.Mkdir(absPath, perm); err != nil {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return "", mapped
		}
		rh.MarkCompleted(nil, nil)
		return "", nil
	}

	// Find first non-existent ancestor to match Node.js fs.mkdir({recursive:true}) return value.
	var missing []string
	cur := absPath
	for {
		info, sErr := os.Stat(cur)
		if sErr == nil {
			if !info.IsDir() {
				notDir := newFSError(CodeEEXIST, syscallName, safeDisplay, "", "path exists and is not a directory", fs.ErrExist)
				rh.MarkFailed("already_exists", notDir.Error(), nil)
				return "", notDir
			}
			break
		}
		if !errors.Is(sErr, fs.ErrNotExist) {
			mapped := mapOSError(sErr, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return "", mapped
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if len(missing) == 0 {
		rh.MarkCompleted(nil, nil)
		return "", nil
	}
	firstCreated := ""
	cwd := b.activeCWD(ctx)
	for i := len(missing) - 1; i >= 0; i-- {
		seg := missing[i]
		segDisp := b.redactText(ctx, b.guard.DisplayPath(seg, cwd))
		if err := b.guard.CheckOperation(pathguard.PathOpWrite, segDisp, seg, segDisp); err != nil {
			mapped := mapOSError(err, syscallName, segDisp, "")
			rh.MarkFailed("path_guard", mapped.Error(), nil)
			return "", mapped
		}
		if err := os.Mkdir(seg, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			mapped := mapOSError(err, syscallName, segDisp, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return "", mapped
		}
		if firstCreated == "" {
			firstCreated = seg
		}
	}
	rh.MarkCompleted(nil, nil)
	return firstCreated, nil
}

// Rmdir removes an empty directory (or delegates to Rm when Recursive is true).
func (b *Backend) Rmdir(ctx context.Context, rawPath string, opts RmdirOptions) error {
	return b.rmdirOp(ctx, false, "rmdir", rawPath, opts)
}

// RmdirSync is the synchronous counterpart of Rmdir.
func (b *Backend) RmdirSync(ctx context.Context, rawPath string, opts RmdirOptions) error {
	return b.rmdirOp(ctx, true, "rmdirSync", rawPath, opts)
}

func (b *Backend) rmdirOp(ctx context.Context, syncCall bool, syscallName, rawPath string, opts RmdirOptions) error {
	if opts.Recursive {
		return b.rmOp(ctx, syncCall, syscallName, rawPath, RmOptions{Recursive: true}, true)
	}
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, rawPath, "", receipts.KindFSRemove); err != nil {
		return err
	}

	absPath, displayPath, hops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, syscallName, safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSRemove, true, safeDisplay)
	if err := b.guard.CheckUnlinkTarget(absPath, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}

	if err := b.checkApproval(ctx, syncCall, syscallName, "", approval.Action{
		Kind:           approval.ActionFSDelete,
		Mutating:       true,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         syscallName,
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSDelete, absPath, syscallName),
	}, rh); err != nil {
		return err
	}

	// Post-approval TOCTOU canonical target re-verification.
	reAbs, reDisp, reHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, rawPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckUnlinkTarget(reAbs, rawPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, syscallName, safeDisplay, "", "target directory changed during rmdir", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	var rmdirLease *approval.WriteLease
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		rmdirLease, wgErr = wg.BeginWrite(owner, absPath, safeDisplay, "")
		if wgErr != nil {
			mapped := mapOSError(wgErr, syscallName, safeDisplay, "")
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
		defer rmdirLease.Release()
	}

	info, err := os.Lstat(absPath)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if !info.IsDir() {
		notDir := newFSError(CodeENOTDIR, syscallName, safeDisplay, "", "not a directory", nil)
		rh.MarkFailed("not_dir", notDir.Error(), nil)
		return notDir
	}

	rh.MarkStarted(nil)
	if err := os.Remove(absPath); err != nil {
		mapped := mapOSError(err, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if tr := b.activeTracker(ctx); tr != nil {
		tr.RecordRemovedDir(absPath, info.Mode().Perm())
	}
	if rmdirLease != nil {
		rmdirLease.Commit("missing", "deleted")
	}
	rh.MarkCompleted(nil, nil)
	return nil
}

// Rename moves/renames oldPath to newPath, enforcing PathGuard, Approval, and
// FileDiff tracking on both endpoints.
func (b *Backend) Rename(ctx context.Context, oldPath, newPath string) error {
	return b.renameOp(ctx, false, "rename", oldPath, newPath)
}

// RenameSync is the synchronous counterpart of Rename.
func (b *Backend) RenameSync(ctx context.Context, oldPath, newPath string) error {
	return b.renameOp(ctx, true, "renameSync", oldPath, newPath)
}

func (b *Backend) renameOp(ctx context.Context, syncCall bool, syscallName, oldRaw, newRaw string) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(oldRaw, syscallName); err != nil {
		return err
	}
	if err := validateRawPath(newRaw, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, oldRaw, newRaw, receipts.KindFSWrite); err != nil {
		return err
	}

	oldAbs, oldDisp, oldHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, oldRaw)
	if err != nil {
		safeOld := b.redactText(ctx, oldRaw)
		mapped := mapOSError(err, syscallName, safeOld, b.redactText(ctx, newRaw))
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeOld); rh != nil {
			rh.MarkDenied("path_guard", mapped.Error())
		}
		return mapped
	}
	// Preserve leaf directory entry on destination so renaming onto a symlink never
	// follows the link and overwrites its target file (#442 954de03e01f6).
	newAbs, newDisp, newHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, newRaw)
	if err != nil {
		safeOld := b.redactText(ctx, oldDisp)
		safeNew := b.redactText(ctx, newRaw)
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeNew); rh != nil {
			rh.MarkDenied("path_guard", mapped.Error())
		}
		return mapped
	}
	safeOld := b.redactText(ctx, oldDisp)
	safeNew := b.redactText(ctx, newDisp)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, safeOld+" -> "+safeNew)

	if err := b.guard.CheckUnlinkTarget(oldAbs, oldRaw); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, oldRaw, oldAbs, oldDisp, oldHops); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, newRaw, newAbs, newDisp, newHops); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkDenied("path_guard", mapped.Error())
		return mapped
	}
	cwd := b.activeCWD(ctx)
	if preInfo, lErr := os.Lstat(oldAbs); lErr == nil && preInfo.IsDir() {
		if err := b.guard.CheckRemoveTree(ctx, oldAbs); err != nil {
			mapped := mapOSError(err, syscallName, safeOld, safeNew)
			rh.MarkDenied("path_guard", mapped.Error())
			return mapped
		}
		if err := b.checkRenameDirDestinations(ctx, oldAbs, newAbs, cwd); err != nil {
			mapped := mapOSError(err, syscallName, safeOld, safeNew)
			rh.MarkDenied("path_guard", mapped.Error())
			return mapped
		}
	}

	outOfWS := b.isOutOfWorkspace(oldAbs) || b.isOutOfWorkspace(newAbs)
	if err := b.checkApproval(ctx, syncCall, syscallName, safeNew, approval.Action{
		Kind:           approval.ActionFSWrite,
		Mutating:       true,
		OutOfWorkspace: outOfWS,
		Target:         safeNew,
		Detail:         fmt.Sprintf("%s %s -> %s", syscallName, safeOld, safeNew),
		ResolvedPath:   newAbs,
		ResolvedPaths:  []string{oldAbs, newAbs},
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSWrite, newAbs, syscallName, oldAbs),
	}, rh); err != nil {
		return err
	}

	// Re-verify both canonical paths and full PathGuard rules after approval.
	reOld, reOldDisp, reOldHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, oldRaw)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckUnlinkTarget(reOld, oldRaw); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRemove, oldRaw, reOld, reOldDisp, reOldHops); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(oldAbs, reOld) {
		conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "source path changed during rename", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}
	reNew, reNewDisp, reNewHops, err := b.guard.ResolveLeafPathWithHopsCtx(ctx, newRaw)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, newRaw, reNew, reNewDisp, reNewHops); err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return mapped
	}
	if !sameResolvedPath(newAbs, reNew) {
		conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "destination path changed during rename", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}

	unlock := b.lockPaths(oldAbs, newAbs)
	defer unlock()

	// Coordinate cross-task / parent-vs-subagent rename conflicts & side effects (#463/#464).
	// On case-insensitive filesystems (Windows/macOS), a case-only rename maps to
	// the same CanonicalWriteKey; acquire only ONE lease so it never conflicts with itself!
	var (
		srcRenameLease *approval.WriteLease
		dstRenameLease *approval.WriteLease
		sameWriteKey   = approval.CanonicalWriteKey(oldAbs) == approval.CanonicalWriteKey(newAbs)
	)
	if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
		var wgErr error
		srcRenameLease, wgErr = wg.BeginWrite(owner, oldAbs, safeOld, "")
		if wgErr != nil {
			mapped := mapOSError(wgErr, syscallName, safeOld, safeNew)
			rh.MarkFailed("conflict", mapped.Error(), nil)
			return mapped
		}
		defer srcRenameLease.Release()
		if !sameWriteKey {
			dstRenameLease, wgErr = wg.BeginWrite(owner, newAbs, safeNew, "")
			if wgErr != nil {
				mapped := mapOSError(wgErr, syscallName, safeOld, safeNew)
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			defer dstRenameLease.Release()
		}
	}

	oldInfo, err := os.Lstat(oldAbs)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if oldInfo.IsDir() {
		if !sameResolvedPath(oldAbs, newAbs) && isPathSubtree(oldAbs, newAbs) {
			selfErr := newFSError(CodeEINVAL, syscallName, safeOld, safeNew, "cannot rename directory into itself", nil)
			rh.MarkFailed("invalid_argument", selfErr.Error(), nil)
			return selfErr
		}
		// Prevent renaming a directory containing protected/sensitive files out of
		// its rule OR moving descendants into ProtectedWritePaths (#442 fd72d2db7ff6).
		if err := b.guard.CheckRemoveTree(ctx, oldAbs); err != nil {
			mapped := mapOSError(err, syscallName, safeOld, safeNew)
			rh.MarkDenied("path_guard", mapped.Error())
			return mapped
		}
		if err := b.checkRenameDirDestinations(ctx, oldAbs, newAbs, cwd); err != nil {
			mapped := mapOSError(err, syscallName, safeOld, safeNew)
			rh.MarkDenied("path_guard", mapped.Error())
			return mapped
		}
	}

	tracker := b.activeTracker(ctx)
	var (
		srcRaw       []byte
		srcTracked   bool
		srcOversized bool
		srcVer       string
		dstRaw       []byte
		dstInfo      fs.FileInfo
		dstExisted   bool
		dstTracked   bool
		dstOversized bool
		dstVer       string
		dstPerm      fs.FileMode = 0o644
	)
	if oldInfo.Mode().IsRegular() && tracker != nil {
		if oldInfo.Size() <= b.maxFileBytes {
			raw, rErr := os.ReadFile(oldAbs)
			if rErr != nil {
				mapped := mapOSError(rErr, syscallName, safeOld, safeNew)
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			if err := tracker.CheckPrecondition(oldAbs, "", raw, true); err != nil {
				mapped := mapOSError(err, syscallName, safeOld, safeNew)
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			srcRaw = raw
			srcVer = filediff.VersionOf(raw)
		} else {
			ver, vErr := computeStreamedFileVersion(oldAbs)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeOld, safeNew)
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			if err := tracker.CheckPreconditionVersion(oldAbs, "", ver); err != nil {
				mapped := mapOSError(err, syscallName, safeOld, safeNew)
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
			srcOversized = true
			srcVer = ver
		}
		srcTracked = true
	}

	if dInfo, sErr := os.Lstat(newAbs); sErr == nil {
		// Refuse overwriting a symbolic link destination so neither the symlink
		// target nor an untrackable link entry is silently destroyed (#442 954de03e01f6).
		if dInfo.Mode()&fs.ModeSymlink != 0 && !sameResolvedPath(oldAbs, newAbs) {
			if err := b.guard.CheckUnlinkTarget(newAbs, newRaw); err != nil {
				mapped := mapOSError(err, syscallName, safeOld, safeNew)
				rh.MarkDenied("path_guard", mapped.Error())
				return mapped
			}
			symErr := newFSError(CodeEPERM, syscallName, safeOld, safeNew, "cannot overwrite symbolic link destination with rename", pathguard.ErrPathGuardDenied)
			rh.MarkFailed("path_guard", symErr.Error(), nil)
			return symErr
		}
		dstInfo = dInfo
		if !oldInfo.Mode().IsRegular() && !oldInfo.IsDir() && dInfo.Mode().IsRegular() && !sameResolvedPath(oldAbs, newAbs) && !os.SameFile(oldInfo, dInfo) {
			// Refuse silently overwriting a tracked/existing regular file with a
			// symlink or special file whose overwrite cannot be represented cleanly
			// in filediff/undo tracking.
			ovErr := newFSError(CodeEPERM, syscallName, safeOld, safeNew, "cannot overwrite existing regular file with non-regular source via rename", pathguard.ErrPathGuardDenied)
			rh.MarkFailed("path_guard", ovErr.Error(), nil)
			return ovErr
		}
		if dInfo.Mode().IsRegular() && tracker != nil {
			if dInfo.Size() <= b.maxFileBytes {
				raw, _, rErr := readRegularFileBounded(newAbs, b.maxFileBytes)
				if rErr != nil {
					mapped := mapOSError(rErr, syscallName, safeOld, safeNew)
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				if err := tracker.CheckPrecondition(newAbs, "", raw, true); err != nil {
					mapped := mapOSError(err, syscallName, safeOld, safeNew)
					rh.MarkFailed("conflict", mapped.Error(), nil)
					return mapped
				}
				dstRaw = raw
				dstVer = filediff.VersionOf(raw)
			} else {
				ver, vErr := computeStreamedFileVersion(newAbs)
				if vErr != nil {
					mapped := mapOSError(vErr, syscallName, safeOld, safeNew)
					rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
					return mapped
				}
				if err := tracker.CheckPreconditionVersion(newAbs, "", ver); err != nil {
					mapped := mapOSError(err, syscallName, safeOld, safeNew)
					rh.MarkFailed("conflict", mapped.Error(), nil)
					return mapped
				}
				dstOversized = true
				dstVer = ver
			}
			dstExisted = true
			dstPerm = dInfo.Mode().Perm()
			dstTracked = true
		}
	} else if !errors.Is(sErr, fs.ErrNotExist) {
		mapped := mapOSError(sErr, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	} else {
		// Destination does not currently exist: still check tracker precondition
		// so an externally deleted destination triggers ERR_DORO_CONFLICT instead
		// of being silently recreated.
		if tracker != nil && !sameResolvedPath(oldAbs, newAbs) {
			if err := tracker.CheckPrecondition(newAbs, "", nil, false); err != nil {
				mapped := mapOSError(err, syscallName, safeOld, safeNew)
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return mapped
			}
		}
		if srcTracked {
			dstTracked = true
			dstPerm = oldInfo.Mode().Perm()
		}
	}

	isSameTarget := sameResolvedPath(oldAbs, newAbs) || (dstInfo != nil && os.SameFile(oldInfo, dstInfo))

	var srcGitState, dstGitState filediff.GitState
	if srcTracked {
		srcGitState = b.detectGitState(ctx, oldAbs)
	}
	if dstTracked && !isSameTarget {
		dstGitState = b.detectGitState(ctx, newAbs)
	}
	if ctx.Err() != nil {
		rh.MarkFailed("canceled", "context canceled before rename", nil)
		return ctx.Err()
	}

	// Re-verify source/destination identity & versions right before os.Rename.
	if curOldInfo, err := os.Lstat(oldAbs); err != nil || !os.SameFile(oldInfo, curOldInfo) {
		conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "source changed before rename", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return conflict
	}
	if srcTracked {
		var curSrcVer string
		if srcOversized {
			v, vErr := computeStreamedFileVersion(oldAbs)
			if vErr != nil {
				mapped := mapOSError(vErr, syscallName, safeOld, safeNew)
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curSrcVer = v
		} else {
			curRaw, rErr := os.ReadFile(oldAbs)
			if rErr != nil {
				mapped := mapOSError(rErr, syscallName, safeOld, safeNew)
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			curSrcVer = filediff.VersionOf(curRaw)
		}
		if curSrcVer != srcVer {
			conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "source file changed before rename", filediff.ErrConcurrentModification)
			rh.MarkFailed("conflict", conflict.Error(), nil)
			return conflict
		}
	}
	if !sameResolvedPath(oldAbs, newAbs) {
		if curDstInfo, dErr := os.Lstat(newAbs); dErr == nil {
			if curDstInfo.Mode()&fs.ModeSymlink != 0 {
				symErr := newFSError(CodeEPERM, syscallName, safeOld, safeNew, "cannot overwrite symbolic link destination with rename", pathguard.ErrPathGuardDenied)
				rh.MarkFailed("path_guard", symErr.Error(), nil)
				return symErr
			}
			if dstInfo == nil || !os.SameFile(dstInfo, curDstInfo) {
				conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "destination changed before rename", filediff.ErrConcurrentModification)
				rh.MarkFailed("conflict", conflict.Error(), nil)
				return conflict
			}
			if dstTracked && dstExisted {
				var curDstVer string
				if dstOversized {
					v, vErr := computeStreamedFileVersion(newAbs)
					if vErr != nil {
						mapped := mapOSError(vErr, syscallName, safeOld, safeNew)
						rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
						return mapped
					}
					curDstVer = v
				} else {
					curRaw, rErr := os.ReadFile(newAbs)
					if rErr != nil {
						mapped := mapOSError(rErr, syscallName, safeOld, safeNew)
						rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
						return mapped
					}
					curDstVer = filediff.VersionOf(curRaw)
				}
				if curDstVer != dstVer {
					conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "destination file changed before rename", filediff.ErrConcurrentModification)
					rh.MarkFailed("conflict", conflict.Error(), nil)
					return conflict
				}
			}
		} else if errors.Is(dErr, fs.ErrNotExist) {
			if dstInfo != nil {
				conflict := newFSError(CodeConflict, syscallName, safeOld, safeNew, "destination disappeared before rename", filediff.ErrConcurrentModification)
				rh.MarkFailed("conflict", conflict.Error(), nil)
				return conflict
			}
		} else {
			mapped := mapOSError(dErr, syscallName, safeOld, safeNew)
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
	}

	if srcTracked {
		if srcOversized {
			tracker.CaptureBaselineWithoutSnapshot(oldAbs, safeOld, srcVer, oldInfo.Mode().Perm(), srcGitState)
		} else {
			tracker.CaptureBaselineOnce(oldAbs, safeOld, srcRaw, oldInfo.Mode().Perm(), true, srcGitState)
		}
	}
	if dstTracked && !isSameTarget {
		if dstOversized {
			tracker.CaptureBaselineWithoutSnapshot(newAbs, safeNew, dstVer, dstPerm, dstGitState)
		} else {
			tracker.CaptureBaselineOnce(newAbs, safeNew, dstRaw, dstPerm, dstExisted, dstGitState)
		}
	}

	rh.MarkStarted(nil)
	if err := os.Rename(oldAbs, newAbs); err != nil {
		if srcTracked {
			tracker.DiscardPendingBaseline(oldAbs)
		}
		if dstTracked && !isSameTarget {
			tracker.DiscardPendingBaseline(newAbs)
		}
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	var diffStat *receipts.DiffStat
	if srcTracked && !isSameTarget {
		tracker.RecordMutation(oldAbs, safeOld, "deleted", srcRaw, nil, "")
		changeType := "created"
		if dstExisted {
			changeType = "modified"
		}
		fd := tracker.RecordMutation(newAbs, safeNew, changeType, dstRaw, srcRaw, srcVer)
		diffStat = &receipts.DiffStat{
			ChangeType: fd.ChangeType,
			Additions:  fd.Additions,
			Deletions:  fd.Deletions,
			Binary:     fd.Binary,
			Version:    fd.NewVersion,
			DiffID:     fd.ID,
		}
	} else if oldInfo.IsDir() {
		diffStat = &receipts.DiffStat{ChangeType: "renamed_dir_non_undoable"}
	} else if !isSameTarget {
		diffStat = &receipts.DiffStat{ChangeType: "renamed_non_undoable"}
	}
	if !isSameTarget {
		if srcRenameLease != nil {
			if sameWriteKey {
				dstCommitVer := srcVer
				if dstCommitVer == "" {
					dstCommitVer = "renamed"
				}
				srcRenameLease.Commit(dstCommitVer, "renamed")
			} else {
				srcRenameLease.Commit("missing", "deleted")
			}
		}
		if dstRenameLease != nil {
			dstCommitVer := srcVer
			if dstCommitVer == "" {
				dstCommitVer = "renamed"
			}
			dstChange := "renamed"
			if dstExisted {
				dstChange = "modified"
			}
			dstRenameLease.Commit(dstCommitVer, dstChange)
		}
	}
	rh.MarkCompleted(diffStat, nil)
	return nil
}

// checkRenameDirDestinations walks oldAbs (without following symlinks) and
// verifies every descendant's projected destination path under newAbs against
// PathGuard's PathOpWrite rules (blocking ProtectedWritePaths bypasses via dir rename).
func (b *Backend) checkRenameDirDestinations(ctx context.Context, oldAbs, newAbs, cwd string) error {
	return filepath.WalkDir(oldAbs, func(cur string, d fs.DirEntry, walkErr error) error {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		if walkErr != nil {
			return fmt.Errorf("%w: cannot inspect directory tree before rename: %v", pathguard.ErrPathGuardDenied, walkErr)
		}
		if cur == oldAbs {
			return nil
		}
		rel, err := filepath.Rel(oldAbs, cur)
		if err != nil {
			return err
		}
		dstChild := filepath.Join(newAbs, rel)
		dstDisp := b.guard.DisplayPath(dstChild, cwd)
		return b.guard.CheckOperation(pathguard.PathOpWrite, dstDisp, dstChild, dstDisp)
	})
}

// CopyFile copies src to dest through governed read and atomic write pipelines.
func (b *Backend) CopyFile(ctx context.Context, src, dest string, modeFlags int) error {
	return b.copyFileOp(ctx, false, "copyFile", src, dest, modeFlags)
}

// CopyFileSync is the synchronous counterpart of CopyFile.
func (b *Backend) CopyFileSync(ctx context.Context, src, dest string, modeFlags int) error {
	return b.copyFileOp(ctx, true, "copyFileSync", src, dest, modeFlags)
}

func (b *Backend) copyFileOp(ctx context.Context, syncCall bool, syscallName, src, dest string, modeFlags int) error {
	_, err := b.copyFileOpWithBudget(ctx, syncCall, syscallName, src, dest, modeFlags, -1)
	return err
}

func (b *Backend) copyFileOpWithBudget(ctx context.Context, syncCall bool, syscallName, src, dest string, modeFlags int, maxRemaining int64) (int64, error) {
	readName := "readFile"
	writeName := "writeFile"
	if syncCall {
		readName = "readFileSync"
		writeName = "writeFileSync"
	}
	// Use governed raw byte read so internal disk-to-disk copy preserves exact
	// bytes without substituting secret redaction placeholders (#442 dccc5baf764a).
	data, err := b.readFileRaw(ctx, syncCall, readName, src, ReadFileOptions{})
	if err != nil {
		return 0, err
	}
	if maxRemaining >= 0 && int64(len(data)) > maxRemaining {
		return 0, newFSError(CodeEFBIG, syscallName, b.redactText(ctx, src), b.redactText(ctx, dest), fmt.Sprintf("recursive cp exceeded maximum batch byte limit %d", b.maxBatchBytes), ErrFileTooLarge)
	}
	flag := "w"
	if modeFlags&COPYFILE_EXCL != 0 {
		flag = "wx"
	}
	if err := b.writeFile(ctx, syncCall, writeName, dest, data, WriteFileOptions{
		Flag:   flag,
		IsText: false,
	}); err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

// Cp copies files or directory trees (with Recursive, Force, ErrorOnExist).
func (b *Backend) Cp(ctx context.Context, src, dest string, opts CpOptions) error {
	return b.cpOp(ctx, false, "cp", src, dest, opts)
}

// CpSync is the synchronous counterpart of Cp.
func (b *Backend) CpSync(ctx context.Context, src, dest string, opts CpOptions) error {
	return b.cpOp(ctx, true, "cpSync", src, dest, opts)
}

func (b *Backend) cpOp(ctx context.Context, syncCall bool, syscallName, srcRaw, destRaw string, opts CpOptions) error {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(srcRaw, syscallName); err != nil {
		return err
	}
	if err := validateRawPath(destRaw, syscallName); err != nil {
		return err
	}
	if err := b.checkCapWrite(ctx, syscallName, srcRaw, destRaw, receipts.KindFSWrite); err != nil {
		return err
	}

	force := true
	if opts.Force != nil {
		force = *opts.Force
	}
	copyFlags := 0
	if !force && opts.ErrorOnExist {
		copyFlags = COPYFILE_EXCL
	}

	// Preserve leaf symlink detection on top-level source so dereference: false
	// rejects top-level symlinks consistently with recursive traversal.
	if !opts.Dereference {
		leafAbs, leafDisp, leafHops, lErr := b.guard.ResolveLeafPathWithHopsCtx(ctx, srcRaw)
		if lErr != nil {
			return mapOSError(lErr, syscallName, b.redactText(ctx, srcRaw), b.redactText(ctx, destRaw))
		}
		if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, srcRaw, leafAbs, leafDisp, leafHops); err != nil {
			return mapOSError(err, syscallName, b.redactText(ctx, leafDisp), b.redactText(ctx, destRaw))
		}
		if lInfo, statErr := os.Lstat(leafAbs); statErr == nil && lInfo.Mode()&fs.ModeSymlink != 0 {
			return newFSError(CodeEPERM, syscallName, b.redactText(ctx, leafDisp), b.redactText(ctx, destRaw), "copying symbolic links without dereference is not permitted", ErrMethodNotImplemented)
		}
	}

	srcAbs, srcDisp, srcHops, err := b.guard.ResolvePathWithHopsCtx(ctx, srcRaw, true)
	if err != nil {
		return mapOSError(err, syscallName, b.redactText(ctx, srcRaw), b.redactText(ctx, destRaw))
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, srcRaw, srcAbs, srcDisp, srcHops); err != nil {
		return mapOSError(err, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, destRaw))
	}
	info, err := os.Stat(srcAbs)
	if err != nil {
		return mapOSError(err, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, destRaw))
	}
	if !info.IsDir() {
		// Enforce destination PathGuard & Approval via copyFileOp BEFORE checking
		// existence (no pre-guard / pre-approval existence oracle on dest!).
		if !force {
			err := b.copyFileOp(ctx, syncCall, syscallName, srcRaw, destRaw, COPYFILE_EXCL)
			if err != nil {
				var fsErr *FSError
				if !opts.ErrorOnExist && errors.As(err, &fsErr) && fsErr.Code == CodeEEXIST {
					return nil
				}
				return err
			}
			return nil
		}
		return b.copyFileOp(ctx, syncCall, syscallName, srcRaw, destRaw, copyFlags)
	}

	if !opts.Recursive {
		return newFSError(CodeEISDIR, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, destRaw), "cannot copy directory without recursive: true", nil)
	}

	dstAbs, dstDisp, dstHops, err := b.guard.ResolvePathWithHopsCtx(ctx, destRaw, false)
	if err != nil {
		return mapOSError(err, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, destRaw))
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpWrite, destRaw, dstAbs, dstDisp, dstHops); err != nil {
		return mapOSError(err, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp))
	}
	// Self-copy guard: refuse copying a directory onto itself or into a subdirectory of itself.
	if sameResolvedPath(srcAbs, dstAbs) || isPathSubtree(srcAbs, dstAbs) {
		return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), "cannot copy a directory into itself", nil)
	}
	if _, err := b.mkdirOp(ctx, syncCall, syscallName, destRaw, MkdirOptions{Recursive: true}); err != nil {
		return err
	}

	var (
		copiedFiles int
		copiedBytes int64
	)
	return filepath.WalkDir(srcAbs, func(cur string, d fs.DirEntry, wErr error) error {
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		if wErr != nil {
			return wErr
		}
		if cur == srcAbs {
			return nil
		}
		allowed, cErr := b.guard.CheckEntry(cur, d)
		if cErr != nil {
			return mapOSError(cErr, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp))
		}
		if !allowed || b.guard.IsSensitiveForTraversal(cur) {
			// Never silently report success while omitting protected/disallowed files.
			// Use only srcDisp/dstDisp in error text so protected child names are not disclosed.
			denyErr := newFSError(CodeEACCES, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), "recursive copy cannot include protected or disallowed entry", pathguard.ErrPathGuardDenied)
			if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSWrite, true, b.redactText(ctx, dstDisp)); rh != nil {
				rh.MarkDenied("path_guard", denyErr.Error())
			}
			return denyErr
		}
		rel, err := filepath.Rel(srcAbs, cur)
		if err != nil {
			return err
		}
		targetPath := filepath.Join(dstAbs, rel)
		if d.IsDir() {
			_, err := b.mkdirOp(ctx, syncCall, syscallName, targetPath, MkdirOptions{Recursive: true})
			return err
		}
		if d.Type()&fs.ModeIrregular != 0 {
			return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath), "cannot copy irregular file", nil)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if !opts.Dereference {
				return newFSError(CodeEPERM, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath), "copying symbolic links without dereference is not permitted", ErrMethodNotImplemented)
			}
			// Dereferencing symlink: resolve and verify the real target first and
			// bill its actual target size against the batch byte budget.
			tAbs, tDisp, tHops, tErr := b.guard.ResolvePathWithHopsCtx(ctx, cur, true)
			if tErr != nil {
				return mapOSError(tErr, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp))
			}
			if err := b.guard.CheckOperationWithHops(pathguard.PathOpRead, cur, tAbs, tDisp, tHops); err != nil {
				return mapOSError(err, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp))
			}
			tInfo, sErr := os.Stat(tAbs)
			if sErr != nil {
				return mapOSError(sErr, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp))
			}
			if !tInfo.Mode().IsRegular() {
				return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath), "cannot dereference non-regular symlink target during copy", nil)
			}
			if copiedBytes+tInfo.Size() > b.maxBatchBytes {
				return newFSError(CodeEFBIG, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), fmt.Sprintf("recursive cp exceeded maximum batch byte limit %d", b.maxBatchBytes), ErrFileTooLarge)
			}
		} else {
			fi, fErr := d.Info()
			if fErr != nil {
				return mapOSError(fErr, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath))
			}
			if !fi.Mode().IsRegular() {
				return newFSError(CodeEINVAL, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath), "cannot copy non-regular file", nil)
			}
			if copiedBytes+fi.Size() > b.maxBatchBytes {
				return newFSError(CodeEFBIG, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), fmt.Sprintf("recursive cp exceeded maximum batch byte limit %d", b.maxBatchBytes), ErrFileTooLarge)
			}
		}
		copiedFiles++
		if copiedFiles > b.maxBatchFiles {
			return newFSError(CodeTooManyEntries, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), fmt.Sprintf("recursive cp exceeded maximum file limit %d", b.maxBatchFiles), ErrTooManyEntries)
		}
		remaining := b.maxBatchBytes - copiedBytes
		if !force {
			n, err := b.copyFileOpWithBudget(ctx, syncCall, syscallName, cur, targetPath, COPYFILE_EXCL, remaining)
			if err != nil {
				var fsErr *FSError
				if !opts.ErrorOnExist && errors.As(err, &fsErr) && fsErr.Code == CodeEEXIST {
					return nil
				}
				return err
			}
			copiedBytes += n
			return nil
		}
		n, err := b.copyFileOpWithBudget(ctx, syncCall, syscallName, cur, targetPath, copyFlags, remaining)
		if err != nil {
			return err
		}
		copiedBytes += n
		return nil
	})
}
