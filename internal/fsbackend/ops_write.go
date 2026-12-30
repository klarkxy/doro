package fsbackend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
		Flag: flag,
		Mode: opts.Mode,
	})
}

// AppendFileSync is the synchronous counterpart of AppendFile.
func (b *Backend) AppendFileSync(ctx context.Context, rawPath string, data []byte, opts AppendFileOptions) error {
	flag := opts.Flag
	if flag == "" {
		flag = "a"
	}
	return b.writeFile(ctx, true, "appendFileSync", rawPath, data, WriteFileOptions{
		Flag: flag,
		Mode: opts.Mode,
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

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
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
	}, rh); err != nil {
		return err
	}

	// Post-approval TOCTOU re-verification: reject canonical target changes.
	approvedAbs := absPath
	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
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
		existed           bool
		existingOversized bool
		existingStreamVer string
		perm              = opts.Mode.Perm()
	)
	if perm == 0 {
		perm = 0o644
	}
	if info, statErr := os.Stat(approvedAbs); statErr == nil {
		if info.IsDir() {
			dirErr := newFSError(CodeEISDIR, syscallName, safeDisplay, "", "cannot overwrite directory with a file", nil)
			rh.MarkFailed("is_dir", dirErr.Error(), nil)
			return dirErr
		}
		if exclusive {
			existErr := newFSError(CodeEEXIST, syscallName, safeDisplay, "", "file already exists", fs.ErrExist)
			rh.MarkFailed("already_exists", existErr.Error(), nil)
			return existErr
		}
		existed = true
		perm = info.Mode().Perm()
		if info.Size() <= b.maxFileBytes {
			raw, rErr := os.ReadFile(approvedAbs)
			if rErr != nil {
				mapped := mapOSError(rErr, syscallName, safeDisplay, "")
				rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
				return mapped
			}
			existingRaw = raw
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
			existingStreamVer = ver
		}
	} else if !os.IsNotExist(statErr) {
		mapped := mapOSError(statErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	// Implicit optimistic concurrency check: if this task previously read or wrote
	// the file and an external actor modified it on disk, refuse to silently overwrite!
	tracker := b.activeTracker(ctx)
	if existingOversized {
		if err := tracker.CheckPreconditionVersion(approvedAbs, "", existingStreamVer); err != nil {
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

	changeType := "created"
	if existed {
		changeType = "modified"
	}
	newVer := filediff.VersionOf(finalBytes)

	rh.MarkStarted(nil)

	// Re-verify parent & target before mutating disk.
	reAbs2, reDisp2, reHops2, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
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

	baselineRaw := existingRaw
	if existingOversized {
		baselineRaw = oversizedBaselineSentinel()
	}
	if tracker != nil {
		gitState := b.detectGitState(ctx, approvedAbs)
		tracker.CaptureBaselineOnce(approvedAbs, safeDisplay, baselineRaw, perm, existed, gitState)
	}

	var writeErr error
	if exclusive {
		writeErr = writeFileExclusive(approvedAbs, finalBytes, perm)
	} else {
		writeErr = filediff.WriteFileAtomic(ctx, approvedAbs, finalBytes, perm)
	}
	if writeErr != nil {
		if tracker != nil {
			tracker.DiscardPendingBaseline(approvedAbs)
		}
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		mapped := mapOSError(writeErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	var diffStat *receipts.DiffStat
	if tracker != nil {
		fd := tracker.RecordMutation(approvedAbs, safeDisplay, changeType, baselineRaw, finalBytes, newVer)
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
	rh.MarkCompleted(diffStat, nil)
	return nil
}

func writeFileExclusive(absPath string, data []byte, perm fs.FileMode) error {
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
	var oldRaw []byte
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
			oldRaw = oversizedBaselineSentinel()
		}
		gitState := b.detectGitState(ctx, absPath)
		tracker.CaptureBaselineOnce(absPath, safeDisplay, oldRaw, info.Mode().Perm(), true, gitState)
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
	rh.MarkCompleted(diffStat, nil)
	return nil
}

// Rm removes files or directories (with Force and Recursive support).
// Recursive removal never follows symlinks, validates every entry under
// PathGuard, and captures regular-file baselines up to MaxBatchFiles/MaxBatchBytes.
func (b *Backend) Rm(ctx context.Context, rawPath string, opts RmOptions) error {
	return b.rmOp(ctx, false, "rm", rawPath, opts)
}

// RmSync is the synchronous counterpart of Rm.
func (b *Backend) RmSync(ctx context.Context, rawPath string, opts RmOptions) error {
	return b.rmOp(ctx, true, "rmSync", rawPath, opts)
}

func (b *Backend) rmOp(ctx context.Context, syncCall bool, syscallName, rawPath string, opts RmOptions) error {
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

	info, lstatErr := os.Lstat(absPath)
	if lstatErr != nil {
		if os.IsNotExist(lstatErr) && opts.Force {
			rh.MarkCompleted(nil, nil)
			return nil
		}
		mapped := mapOSError(lstatErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	if !info.IsDir() {
		tracker := b.activeTracker(ctx)
		var oldRaw []byte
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
				oldRaw = oversizedBaselineSentinel()
			}
			tracker.CaptureBaselineOnce(absPath, safeDisplay, oldRaw, info.Mode().Perm(), true, b.detectGitState(ctx, absPath))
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

	// Enumerate tree without following symlinks so we can snapshot files up to
	// budget and enforce preconditions BEFORE removing anything.
	type rmFile struct {
		abs  string
		disp string
		raw  []byte
		perm fs.FileMode
	}
	var (
		files            []rmFile
		nonFileEntries   []string // symlinks, sockets, etc.
		dirs             []string
		snapBytes        int64
		snapshotOverflow bool
		cwd              = b.activeCWD(ctx)
		tracker          = b.activeTracker(ctx)
	)
	walkErr := filepath.WalkDir(absPath, func(cur string, d fs.DirEntry, wErr error) error {
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		if wErr != nil {
			return wErr
		}
		dispCur := b.redactText(ctx, b.guard.DisplayPath(cur, cwd))
		if err := b.guard.CheckOperation(pathguard.PathOpRemove, dispCur, cur, dispCur); err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, cur)
			return nil
		}
		linfo, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if !linfo.Mode().IsRegular() {
			nonFileEntries = append(nonFileEntries, cur)
			return nil
		}
		rf := rmFile{abs: cur, disp: dispCur, perm: linfo.Mode().Perm()}
		if tracker != nil {
			if linfo.Size() <= b.maxFileBytes && len(files) < b.maxBatchFiles && snapBytes+linfo.Size() <= b.maxBatchBytes {
				raw, rErr := os.ReadFile(cur)
				if rErr != nil {
					return rErr
				}
				if err := tracker.CheckPrecondition(cur, "", raw, true); err != nil {
					return err
				}
				rf.raw = raw
				snapBytes += int64(len(raw))
			} else {
				snapshotOverflow = true
				if tracker.HasKnownVersion(cur) {
					ver, vErr := computeStreamedFileVersion(cur)
					if vErr != nil {
						return vErr
					}
					if err := tracker.CheckPreconditionVersion(cur, "", ver); err != nil {
						return err
					}
				}
				rf.raw = oversizedBaselineSentinel()
			}
		}
		files = append(files, rf)
		return nil
	})
	if walkErr != nil {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		mapped := mapOSError(walkErr, syscallName, safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	rh.MarkStarted(nil)
	for _, rf := range files {
		if tracker != nil {
			gitState := b.detectGitState(ctx, rf.abs)
			tracker.CaptureBaselineOnce(rf.abs, rf.disp, rf.raw, rf.perm, true, gitState)
		}
		if err := os.Remove(rf.abs); err != nil {
			if tracker != nil {
				tracker.DiscardPendingBaseline(rf.abs)
			}
			mapped := mapOSError(err, syscallName, rf.disp, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
		if tracker != nil {
			tracker.RecordMutation(rf.abs, rf.disp, "deleted", rf.raw, nil, "")
		}
	}
	for _, nf := range nonFileEntries {
		if err := os.Remove(nf); err != nil && !os.IsNotExist(err) {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
	}
	// Remove directories bottom-up.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := os.Remove(dirs[i]); err != nil && !os.IsNotExist(err) {
			mapped := mapOSError(err, syscallName, safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return mapped
		}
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
	if perm == 0 {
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
		if !os.IsNotExist(sErr) {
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
		if err := os.Mkdir(seg, perm); err != nil && !os.IsExist(err) {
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
		return b.rmOp(ctx, syncCall, syscallName, rawPath, RmOptions{Recursive: true})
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
	newAbs, newDisp, newHops, err := b.guard.ResolvePathWithHopsCtx(ctx, newRaw, false)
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
	if preInfo, lErr := os.Lstat(oldAbs); lErr == nil && preInfo.IsDir() {
		if err := b.guard.CheckRemoveTree(ctx, oldAbs); err != nil {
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
	reNew, reNewDisp, reNewHops, err := b.guard.ResolvePathWithHopsCtx(ctx, newRaw, false)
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

	oldInfo, err := os.Lstat(oldAbs)
	if err != nil {
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}
	if oldInfo.IsDir() {
		// Prevent renaming a directory containing protected/sensitive files out of its rule.
		if err := b.guard.CheckRemoveTree(ctx, oldAbs); err != nil {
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
		srcStreamVer string
		dstRaw       []byte
		dstExisted   bool
		dstTracked   bool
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
			srcStreamVer = ver
			srcRaw = oversizedBaselineSentinel()
		}
		srcTracked = true
	}

	if dstInfo, sErr := os.Lstat(newAbs); sErr == nil {
		if dstInfo.Mode().IsRegular() && tracker != nil {
			if dstInfo.Size() <= b.maxFileBytes {
				raw, rErr := os.ReadFile(newAbs)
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
				dstRaw = oversizedBaselineSentinel()
			}
			dstExisted = true
			dstPerm = dstInfo.Mode().Perm()
			dstTracked = true
		}
	} else if !os.IsNotExist(sErr) {
		mapped := mapOSError(sErr, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	} else if srcTracked {
		dstTracked = true
		dstPerm = oldInfo.Mode().Perm()
	}

	if srcTracked {
		tracker.CaptureBaselineOnce(oldAbs, safeOld, srcRaw, oldInfo.Mode().Perm(), true, b.detectGitState(ctx, oldAbs))
	}
	if dstTracked && !sameResolvedPath(oldAbs, newAbs) {
		tracker.CaptureBaselineOnce(newAbs, safeNew, dstRaw, dstPerm, dstExisted, b.detectGitState(ctx, newAbs))
	}

	rh.MarkStarted(nil)
	if err := os.Rename(oldAbs, newAbs); err != nil {
		if srcTracked {
			tracker.DiscardPendingBaseline(oldAbs)
		}
		if dstTracked && !sameResolvedPath(oldAbs, newAbs) {
			tracker.DiscardPendingBaseline(newAbs)
		}
		mapped := mapOSError(err, syscallName, safeOld, safeNew)
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return mapped
	}

	var diffStat *receipts.DiffStat
	if srcTracked && !sameResolvedPath(oldAbs, newAbs) {
		tracker.RecordMutation(oldAbs, safeOld, "deleted", srcRaw, nil, "")
		changeType := "created"
		if dstExisted {
			changeType = "modified"
		}
		newVer := srcStreamVer
		if !srcOversized {
			newVer = filediff.VersionOf(srcRaw)
		}
		fd := tracker.RecordMutation(newAbs, safeNew, changeType, dstRaw, srcRaw, newVer)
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
	}
	rh.MarkCompleted(diffStat, nil)
	return nil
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
	readName := "readFile"
	writeName := "writeFile"
	if syncCall {
		readName = "readFileSync"
		writeName = "writeFileSync"
	}
	data, err := b.readFile(ctx, syncCall, readName, src, ReadFileOptions{})
	if err != nil {
		return err
	}
	flag := "w"
	if modeFlags&COPYFILE_EXCL != 0 {
		flag = "wx"
	}
	return b.writeFile(ctx, syncCall, writeName, dest, data, WriteFileOptions{
		Flag:   flag,
		IsText: false,
	})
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
		if !b.guard.EntryAllowed(cur, d) || b.guard.IsSensitiveForTraversal(cur) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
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
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 && !opts.Dereference {
			return newFSError(CodeEPERM, syscallName, b.redactText(ctx, cur), b.redactText(ctx, targetPath), "copying symbolic links without dereference is not permitted", ErrMethodNotImplemented)
		}
		copiedFiles++
		if copiedFiles > b.maxBatchFiles {
			return newFSError(CodeTooManyEntries, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), fmt.Sprintf("recursive cp exceeded maximum file limit %d", b.maxBatchFiles), ErrTooManyEntries)
		}
		if fi, fErr := d.Info(); fErr == nil {
			copiedBytes += fi.Size()
			if copiedBytes > b.maxBatchBytes {
				return newFSError(CodeEFBIG, syscallName, b.redactText(ctx, srcDisp), b.redactText(ctx, dstDisp), fmt.Sprintf("recursive cp exceeded maximum batch byte limit %d", b.maxBatchBytes), ErrFileTooLarge)
			}
		}
		if !force {
			err := b.copyFileOp(ctx, syncCall, syscallName, cur, targetPath, COPYFILE_EXCL)
			if err != nil {
				var fsErr *FSError
				if !opts.ErrorOnExist && errors.As(err, &fsErr) && fsErr.Code == CodeEEXIST {
					return nil
				}
				return err
			}
			return nil
		}
		return b.copyFileOp(ctx, syncCall, syscallName, cur, targetPath, copyFlags)
	})
}
