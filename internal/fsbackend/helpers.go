package fsbackend

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/approval"
	"github.com/klarkxy/doro/internal/filediff"
	"github.com/klarkxy/doro/internal/hostcap/capstate"
	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/receipts"
	"github.com/klarkxy/doro/mode"
)

// Helper-specific error codes & sentinels for doro/edit (#436).
const (
	CodeEditNoMatch   = "ERR_DORO_EDIT_NO_MATCH"
	CodeEditAmbiguous = "ERR_DORO_EDIT_AMBIGUOUS"
)

var (
	ErrEditNoMatch   = errors.New("fsbackend: edit target not found")
	ErrEditAmbiguous = errors.New("fsbackend: edit target matched multiple locations")
)

// Grep safety bounds (preventing OOM / unbounded scans while emitting honest source_warnings).
const (
	DefaultGrepMaxMatches    = 500
	HardGrepMaxMatches       = 5000
	DefaultGrepMaxFiles      = 20000
	DefaultGrepMaxFileBytes  = 16 * 1024 * 1024 // 16 MiB per file
	DefaultGrepMaxOutputByte = 8 * 1024 * 1024  // 8 MiB response output cap
	DefaultGrepMaxLineChars  = 2000
	MaxGrepContextLines      = 10
)

// EditHunk describes one search-and-replace patch applied by Backend.Edit.
type EditHunk struct {
	Target      string
	Replacement string
	ReplaceAll  bool
}

// EditOptions configures Backend.Edit (single or atomic multi-hunk patch).
type EditOptions struct {
	Target          string
	Replacement     string
	ReplaceAll      bool
	Edits           []EditHunk
	ExpectedVersion string
	DryRun          bool
}

// EditResult reports the outcome of a governed Backend.Edit call.
type EditResult struct {
	Path          string `json:"path"`
	Replacements  int    `json:"replacements"`
	Version       string `json:"version"`
	Additions     int    `json:"additions"`
	Deletions     int    `json:"deletions"`
	Diff          string `json:"diff"`
	DiffTruncated bool   `json:"diffTruncated"`
	DryRun        bool   `json:"dryRun,omitempty"`
}

// GrepOptions configures Backend.Grep.
type GrepOptions struct {
	Path          string
	Glob          string
	Regex         bool
	IgnoreCase    bool
	Context       int
	Mode          string // "content" | "files" | "count"
	Limit         int
	Offset        int
	NoIgnore      bool
	MaxFileBytes  int64 // optional test override (<=0 uses DefaultGrepMaxFileBytes)
	MaxFiles      int   // optional test override (<=0 uses DefaultGrepMaxFiles)
	MaxOutputByte int   // optional test override (<=0 uses DefaultGrepMaxOutputByte)
}

// GrepContextLine represents one line in a merged context hunk.
type GrepContextLine struct {
	Line  int    `json:"line"`
	Text  string `json:"text"`
	Match bool   `json:"match"`
}

// GrepResult reports bounded, secret-redacted search results plus honest truncation metadata.
type GrepResult struct {
	Mode            string `json:"mode"`
	Matches         []any  `json:"matches"`
	Offset          int    `json:"offset"`
	Truncated       bool   `json:"truncated"`
	TruncatedReason string `json:"truncatedReason,omitempty"`
	TextTruncated   bool   `json:"textTruncated,omitempty"`
	IOError         bool   `json:"ioError,omitempty"`
	ScannedFiles    int    `json:"scannedFiles"`
	SkippedIgnored  int    `json:"skippedIgnored"`
	SkippedBinary   int    `json:"skippedBinary"`
	SkippedOversize int    `json:"skippedOversize"`
}

// Edit applies one or more search-and-replace hunks atomically through Backend's
// full 8-step safety pipeline (HostCaps -> PathGuard -> Receipts -> Approval ->
// post-approval re-verify -> implicit/explicit FileDiff concurrency -> BOM/CRLF
// preservation -> atomic write & undo tracking).
func (b *Backend) Edit(ctx context.Context, rawPath string, opts EditOptions) (EditResult, error) {
	ctx = b.withActiveCWD(ctx)
	if err := validateRawPath(rawPath, "edit"); err != nil {
		return EditResult{}, err
	}
	if err := b.checkCapWrite(ctx, "edit", rawPath, "", receipts.KindFSEdit); err != nil {
		return EditResult{}, err
	}

	hunks := opts.Edits
	if len(hunks) == 0 {
		if opts.Target == "" {
			return EditResult{}, newFSError(CodeEINVAL, "edit", b.redactText(ctx, rawPath), "", "edit requires non-empty target or edits[]", nil)
		}
		hunks = []EditHunk{{
			Target:      opts.Target,
			Replacement: opts.Replacement,
			ReplaceAll:  opts.ReplaceAll,
		}}
	}
	for i, h := range hunks {
		if h.Target == "" {
			return EditResult{}, newFSError(CodeEINVAL, "edit", b.redactText(ctx, rawPath), "", fmt.Sprintf("edits[%d].target must be non-empty", i), nil)
		}
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		safe := b.redactText(ctx, rawPath)
		mapped := mapOSError(err, "edit", safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSEdit, !opts.DryRun, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return EditResult{}, mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSEdit, !opts.DryRun, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return EditResult{}, mapped
	}

	if err := b.checkApproval(ctx, false, "edit", "", approval.Action{
		Kind:           approval.ActionFSEdit,
		Mutating:       !opts.DryRun,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("edit hunks=%d dryRun=%t", len(hunks), opts.DryRun),
		ResolvedPath:   absPath,
		ArgsHash:       approval.CanonicalArgsHash(approval.ActionFSEdit, absPath, fmt.Sprintf("hunks=%d dryRun=%t expected=%s", len(hunks), opts.DryRun, strings.TrimSpace(opts.ExpectedVersion))),
	}, rh); err != nil {
		return EditResult{}, err
	}

	// Post-approval TOCTOU canonical target re-verification.
	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, "edit", safeDisplay, "", "target path changed during edit", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return EditResult{}, conflict
	}

	// Serialize read-check-git-commit-record mutations per canonical path (#442 0813c338f9a1).
	unlock := b.lockPaths(absPath)
	defer unlock()

	// Coordinate cross-task / parent-vs-subagent same-file edits (#457).
	var writeLease *approval.WriteLease
	if !opts.DryRun {
		if wg, owner := approval.WriteGuardFromContext(ctx); wg != nil {
			var wgErr error
			writeLease, wgErr = wg.BeginWrite(owner, absPath, safeDisplay, strings.TrimSpace(opts.ExpectedVersion))
			if wgErr != nil {
				mapped := mapOSError(wgErr, "edit", safeDisplay, "")
				rh.MarkFailed("conflict", mapped.Error(), nil)
				return EditResult{}, mapped
			}
			defer writeLease.Release()
		}
	}

	origRaw, info, err := readRegularFileBounded(absPath, b.maxFileBytes)
	if err != nil {
		switch {
		case errors.Is(err, errFileExceededLimit):
			bigErr := newFSError(CodeEFBIG, "edit", safeDisplay, "", fmt.Sprintf("file exceeds maximum allowed %d bytes for edit", b.maxFileBytes), ErrFileTooLarge)
			rh.MarkFailed("file_too_large", bigErr.Error(), nil)
			return EditResult{}, bigErr
		case errors.Is(err, errNonRegularFile):
			nrErr := newFSError(CodeEINVAL, "edit", safeDisplay, "", "cannot edit non-regular file", nil)
			rh.MarkFailed("invalid_argument", nrErr.Error(), nil)
			return EditResult{}, nrErr
		case info != nil && info.IsDir():
			dirErr := newFSError(CodeEISDIR, "edit", safeDisplay, "", "cannot edit a directory", nil)
			rh.MarkFailed("is_dir", dirErr.Error(), nil)
			return EditResult{}, dirErr
		default:
			mapped := mapOSError(err, "edit", safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return EditResult{}, mapped
		}
	}
	if filediff.IsBinary(origRaw) {
		binErr := newFSError(CodeEINVAL, "edit", safeDisplay, "", "cannot edit binary file", nil)
		rh.MarkFailed("binary_file", binErr.Error(), nil)
		return EditResult{}, binErr
	}

	origVer := filediff.VersionOf(origRaw)
	tracker := b.activeTracker(ctx)
	if err := tracker.CheckPrecondition(absPath, strings.TrimSpace(opts.ExpectedVersion), origRaw, true); err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed("conflict", mapped.Error(), nil)
		return EditResult{}, mapped
	}

	// Validate & apply ALL hunks in memory before touching disk (all-or-nothing),
	// enforcing MaxFileBytes BEFORE allocating each expansion (#442 f9ae9c36ae6a).
	// Use filediff.NormalizeLineEndings consistently across content, target, and
	// replacement so standalone CR characters are preserved (not mangled to LF).
	normContent, meta := filediff.NormalizeToLF(origRaw)
	updated := normContent
	totalReplacements := 0
	for i, h := range hunks {
		normTarget := filediff.NormalizeLineEndings(h.Target)
		normRepl := filediff.NormalizeLineEndings(h.Replacement)
		count := strings.Count(updated, normTarget)
		if count == 0 {
			noMatch := newFSError(CodeEditNoMatch, "edit", safeDisplay, "", fmt.Sprintf("edit hunk %d target not found in file", i), ErrEditNoMatch)
			rh.MarkFailed("no_match", noMatch.Error(), nil)
			return EditResult{}, noMatch
		}
		if count > 1 && !h.ReplaceAll {
			ambig := newFSError(CodeEditAmbiguous, "edit", safeDisplay, "", fmt.Sprintf("edit hunk %d target matched %d times; provide more surrounding context or set replaceAll: true", i, count), ErrEditAmbiguous)
			rh.MarkFailed("ambiguous_match", ambig.Error(), nil)
			return EditResult{}, ambig
		}
		nRepl := int64(1)
		if h.ReplaceAll {
			nRepl = int64(count)
		}
		curLen := int64(len(updated))
		delta := int64(len(normRepl)) - int64(len(normTarget))
		if delta > 0 {
			rem := b.maxFileBytes - curLen
			if rem < 0 || rem/delta < nRepl {
				bigErr := newFSError(CodeEFBIG, "edit", safeDisplay, "", fmt.Sprintf("edit result exceeds maximum allowed %d bytes", b.maxFileBytes), ErrFileTooLarge)
				rh.MarkFailed("file_too_large", bigErr.Error(), nil)
				return EditResult{}, bigErr
			}
		}
		if curLen+delta*nRepl > b.maxFileBytes {
			bigErr := newFSError(CodeEFBIG, "edit", safeDisplay, "", fmt.Sprintf("edit result exceeds maximum allowed %d bytes", b.maxFileBytes), ErrFileTooLarge)
			rh.MarkFailed("file_too_large", bigErr.Error(), nil)
			return EditResult{}, bigErr
		}
		if h.ReplaceAll {
			updated = strings.ReplaceAll(updated, normTarget, normRepl)
			totalReplacements += count
		} else {
			updated = strings.Replace(updated, normTarget, normRepl, 1)
			totalReplacements++
		}
	}

	// Pre-check final byte size after CRLF/BOM restoration before allocating.
	finalLen := int64(len(updated))
	if meta.LineEnding == "\r\n" {
		finalLen += int64(strings.Count(updated, "\n"))
	}
	if meta.HasBOM {
		finalLen += 3
	}
	if finalLen > b.maxFileBytes {
		bigErr := newFSError(CodeEFBIG, "edit", safeDisplay, "", fmt.Sprintf("edit result size %d exceeds maximum allowed %d bytes", finalLen, b.maxFileBytes), ErrFileTooLarge)
		rh.MarkFailed("file_too_large", bigErr.Error(), nil)
		return EditResult{}, bigErr
	}

	finalBytes := filediff.RestoreLineEndings(updated, meta)
	if int64(len(finalBytes)) > b.maxFileBytes {
		bigErr := newFSError(CodeEFBIG, "edit", safeDisplay, "", fmt.Sprintf("edit result size %d exceeds maximum allowed %d bytes", len(finalBytes), b.maxFileBytes), ErrFileTooLarge)
		rh.MarkFailed("file_too_large", bigErr.Error(), nil)
		return EditResult{}, bigErr
	}
	newVer := filediff.VersionOf(finalBytes)

	if opts.DryRun {
		diffRes := filediff.ComputeUnifiedDiff(safeDisplay, origRaw, finalBytes, filediff.DiffOptions{
			Redactor: b.activeSecrets(ctx),
		})
		rh.MarkCompleted(&receipts.DiffStat{
			ChangeType: "modified",
			Additions:  diffRes.Additions,
			Deletions:  diffRes.Deletions,
			Binary:     diffRes.Binary,
			Version:    newVer,
		}, nil)
		return EditResult{
			Path:          safeDisplay,
			Replacements:  totalReplacements,
			Version:       newVer,
			Additions:     diffRes.Additions,
			Deletions:     diffRes.Deletions,
			Diff:          diffRes.Unified,
			DiffTruncated: diffRes.Truncated,
			DryRun:        true,
		}, nil
	}

	var gitState filediff.GitState
	if tracker != nil {
		gitState = b.detectGitState(ctx, absPath)
	}
	if ctx.Err() != nil {
		rh.MarkFailed("canceled", "context canceled before edit write", nil)
		return EditResult{}, ctx.Err()
	}

	// Re-verify path identity, file identity, and disk version right before commit
	// so external edits occurring during git probing are never silently overwritten.
	reAbs2, reDisp2, reHops2, err := b.guard.ResolvePathWithHopsCtx(ctx, rawPath, false)
	if err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpEdit, rawPath, reAbs2, reDisp2, reHops2); err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "path_guard"), mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if !sameResolvedPath(absPath, reAbs2) {
		conflict := newFSError(CodeConflict, "edit", safeDisplay, "", "target path changed before edit commit", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return EditResult{}, conflict
	}
	curInfo, err := os.Stat(absPath)
	if err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if curInfo.IsDir() || !os.SameFile(info, curInfo) {
		conflict := newFSError(CodeConflict, "edit", safeDisplay, "", "target file identity changed before edit commit", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return EditResult{}, conflict
	}
	curRaw, err := os.ReadFile(absPath)
	if err != nil {
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return EditResult{}, mapped
	}
	if filediff.VersionOf(curRaw) != origVer {
		conflict := newFSError(CodeConflict, "edit", safeDisplay, "", "file changed on disk before edit commit", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return EditResult{}, conflict
	}

	if tracker != nil {
		tracker.CaptureBaselineOnce(absPath, safeDisplay, origRaw, curInfo.Mode().Perm(), true, gitState)
	}
	rh.MarkStarted(nil)
	if err := filediff.WriteFileAtomic(ctx, absPath, finalBytes, curInfo.Mode().Perm()); err != nil {
		if tracker != nil {
			tracker.DiscardPendingBaseline(absPath)
		}
		if ctx.Err() != nil {
			rh.MarkFailed("canceled", "context canceled during edit write", nil)
			return EditResult{}, ctx.Err()
		}
		mapped := mapOSError(err, "edit", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return EditResult{}, mapped
	}

	var (
		changeType           = "modified"
		additions, deletions int
		diffUnified          string
		diffTrunc            bool
		diffID               string
	)
	if tracker != nil {
		fd := tracker.RecordMutation(absPath, safeDisplay, "modified", origRaw, finalBytes, newVer)
		if fd.ChangeType != "" {
			changeType = fd.ChangeType
		}
		additions = fd.Additions
		deletions = fd.Deletions
		diffUnified = fd.Unified
		diffTrunc = fd.Truncated
		diffID = fd.ID
	} else {
		u := filediff.ComputeUnifiedDiff(safeDisplay, origRaw, finalBytes, filediff.DiffOptions{
			Redactor: b.activeSecrets(ctx),
		})
		additions = u.Additions
		deletions = u.Deletions
		diffUnified = u.Unified
		diffTrunc = u.Truncated
	}
	if writeLease != nil {
		writeLease.Commit(newVer, changeType)
	}
	rh.MarkCompleted(&receipts.DiffStat{
		ChangeType: changeType,
		Additions:  additions,
		Deletions:  deletions,
		Version:    newVer,
		DiffID:     diffID,
	}, nil)

	return EditResult{
		Path:          safeDisplay,
		Replacements:  totalReplacements,
		Version:       newVer,
		Additions:     additions,
		Deletions:     deletions,
		Diff:          diffUnified,
		DiffTruncated: diffTrunc,
	}, nil
}

// Grep performs a bounded, streaming, .gitignore- and PathGuard-aware search
// across files or directory trees without loading entire trees into JS memory.
func (b *Backend) Grep(ctx context.Context, pattern string, opts GrepOptions) (GrepResult, error) {
	ctx = b.withActiveCWD(ctx)
	if pattern == "" {
		return GrepResult{}, newFSError(CodeEINVAL, "grep", "", "", "grep pattern must be non-empty", nil)
	}
	searchPath := strings.TrimSpace(opts.Path)
	if searchPath == "" {
		searchPath = "."
	}
	if err := validateRawPath(searchPath, "grep"); err != nil {
		return GrepResult{}, err
	}
	if err := b.checkCapRead(ctx, "grep", searchPath, receipts.KindFSGrep); err != nil {
		return GrepResult{}, err
	}

	grepMode := opts.Mode
	if grepMode == "" {
		grepMode = "content"
	}
	switch grepMode {
	case "content", "files", "count":
	default:
		return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", `grep mode must be "content", "files", or "count"`, nil)
	}
	if opts.Context < 0 || opts.Context > MaxGrepContextLines {
		return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", fmt.Sprintf("grep context must be between 0 and %d", MaxGrepContextLines), nil)
	}
	if opts.Offset < 0 {
		return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", "grep offset must be >= 0", nil)
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultGrepMaxMatches
	}
	if limit > HardGrepMaxMatches {
		limit = HardGrepMaxMatches
	}
	maxFileBytes := opts.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = DefaultGrepMaxFileBytes
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = DefaultGrepMaxFiles
	}
	maxOutputBytes := opts.MaxOutputByte
	if maxOutputBytes <= 0 {
		maxOutputBytes = DefaultGrepMaxOutputByte
	}

	var matcher func(string) bool
	if opts.Regex {
		pat := pattern
		if opts.IgnoreCase {
			pat = "(?i)" + pat
		}
		re, err := regexp.Compile(pat)
		if err != nil {
			return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", fmt.Sprintf("invalid regex: %v", err), err)
		}
		matcher = re.MatchString
	} else if opts.IgnoreCase {
		lowPat := strings.ToLower(pattern)
		matcher = func(line string) bool { return strings.Contains(strings.ToLower(line), lowPat) }
	} else {
		matcher = func(line string) bool { return strings.Contains(line, pattern) }
	}

	var globPatterns []string
	if strings.TrimSpace(opts.Glob) != "" {
		if strings.IndexByte(opts.Glob, 0) >= 0 {
			return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", "grep glob contains NUL byte", pathguard.ErrPathGuardDenied)
		}
		expanded, expErr := expandGlobBraces(strings.TrimSpace(opts.Glob))
		if expErr != nil {
			return GrepResult{}, newFSError(CodeEINVAL, "grep", b.redactText(ctx, searchPath), "", expErr.Error(), expErr)
		}
		globPatterns = expanded
	}

	absPath, displayPath, hops, err := b.guard.ResolvePathWithHopsCtx(ctx, searchPath, true)
	if err != nil {
		safe := b.redactText(ctx, searchPath)
		mapped := mapOSError(err, "grep", safe, "")
		if rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGrep, false, safe); rh != nil {
			rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		}
		return GrepResult{}, mapped
	}
	safeDisplay := b.redactText(ctx, displayPath)
	rh := receipts.FromContext(ctx).Attempt(receipts.KindFSGrep, false, safeDisplay)
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpGrep, searchPath, absPath, displayPath, hops); err != nil {
		mapped := mapOSError(err, "grep", safeDisplay, "")
		rh.MarkDenied(receiptErrorCategory(mapped, "path_guard"), mapped.Error())
		return GrepResult{}, mapped
	}

	if err := b.checkApproval(ctx, false, "grep", "", approval.Action{
		Kind:           approval.ActionFSRead,
		Mutating:       false,
		OutOfWorkspace: b.isOutOfWorkspace(absPath),
		Target:         safeDisplay,
		Detail:         fmt.Sprintf("grep mode=%s", grepMode),
	}, rh); err != nil {
		return GrepResult{}, err
	}

	reAbs, reDisp, reHops, err := b.guard.ResolvePathWithHopsCtx(ctx, searchPath, true)
	if err != nil || !sameResolvedPath(absPath, reAbs) {
		conflict := newFSError(CodeConflict, "grep", safeDisplay, "", "target path changed during grep", filediff.ErrConcurrentModification)
		rh.MarkFailed("conflict", conflict.Error(), nil)
		return GrepResult{}, conflict
	}
	if err := b.guard.CheckOperationWithHops(pathguard.PathOpGrep, searchPath, reAbs, reDisp, reHops); err != nil {
		mapped := mapOSError(err, "grep", safeDisplay, "")
		rh.MarkFailed("path_guard", mapped.Error(), nil)
		return GrepResult{}, mapped
	}

	rh.MarkStarted(nil)
	info, err := os.Stat(absPath)
	if err != nil {
		mapped := mapOSError(err, "grep", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return GrepResult{}, mapped
	}

	res := GrepResult{
		Mode:    grepMode,
		Matches: make([]any, 0),
		Offset:  opts.Offset,
	}
	cwd := b.activeCWD(ctx)
	seenItems := 0
	outputBytes := 0
	stopErr := errors.New("grep stop")

	addResultItem := func(item any, approxBytes int) bool {
		if seenItems < opts.Offset {
			seenItems++
			return true
		}
		if len(res.Matches) >= limit {
			res.Truncated = true
			if res.TruncatedReason == "" {
				res.TruncatedReason = "maxMatches"
			}
			return false
		}
		if outputBytes+approxBytes > maxOutputBytes {
			res.Truncated = true
			if res.TruncatedReason == "" {
				res.TruncatedReason = "maxOutput"
			}
			return false
		}
		seenItems++
		res.Matches = append(res.Matches, item)
		outputBytes += approxBytes
		return true
	}

	matchesGrepGlobs := func(relSlash, baseName string) (bool, error) {
		if len(globPatterns) == 0 {
			return true, nil
		}
		for _, gp := range globPatterns {
			m1, err := matchGlobPatternCtx(ctx, gp, relSlash)
			if err != nil {
				return false, err
			}
			if m1 {
				return true, nil
			}
			if baseName != "" && baseName != relSlash {
				m2, err := matchGlobPatternCtx(ctx, gp, baseName)
				if err != nil {
					return false, err
				}
				if m2 {
					return true, nil
				}
			}
		}
		return false, nil
	}

	scanFile := func(fileAbs string, size int64) error {
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		if res.ScannedFiles >= maxFiles {
			res.Truncated = true
			if res.TruncatedReason == "" {
				res.TruncatedReason = "maxFiles"
			}
			return stopErr
		}
		res.ScannedFiles++
		if size > maxFileBytes {
			res.SkippedOversize++
			res.Truncated = true
			if res.TruncatedReason == "" {
				res.TruncatedReason = "maxFileBytes"
			}
			return nil
		}

		f, fInfo, err := openRegularFileNoBlock(fileAbs)
		if err != nil {
			if errors.Is(err, errNonRegularFile) || (fInfo != nil && fInfo.IsDir()) {
				return nil
			}
			res.IOError = true
			return nil
		}
		defer f.Close()
		if fInfo.Size() > maxFileBytes {
			res.SkippedOversize++
			res.Truncated = true
			if res.TruncatedReason == "" {
				res.TruncatedReason = "maxFileBytes"
			}
			return nil
		}

		// Sniff first 8 KiB for binary files.
		var sniff [8192]byte
		n, rErr := f.Read(sniff[:])
		if rErr != nil && !errors.Is(rErr, io.EOF) {
			res.IOError = true
			return nil
		}
		if filediff.IsBinary(sniff[:n]) {
			res.SkippedBinary++
			return nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			res.IOError = true
			return nil
		}

		// Snapshot output/pagination state so a mid-file read/scan error rolls
		// back partial hits from this file instead of emitting incomplete counts.
		prevMatchesLen := len(res.Matches)
		prevSeenItems := seenItems
		prevOutputBytes := outputBytes
		prevTruncated := res.Truncated
		prevReason := res.TruncatedReason
		prevTextTruncated := res.TextTruncated

		dispFile := b.redactText(ctx, b.guard.DisplayPath(fileAbs, cwd))
		// Stream-redact registered secrets (including multi-line secrets across
		// chunk boundaries) BEFORE line splitting & matching (#442 aff337db0d90).
		// Allow single lines up to the full file budget (+1 byte for EOF detection).
		srcReader := newGrepRedactingReader(ctx, io.LimitReader(f, maxFileBytes+1), b.activeSecrets(ctx))
		scanner := bufio.NewScanner(srcReader)
		maxTokenSize := int(maxFileBytes) + 1
		if maxTokenSize < 64*1024 {
			maxTokenSize = 64 * 1024
		}
		scanner.Buffer(make([]byte, 0, 64*1024), maxTokenSize)

		useContext := grepMode == "content" && opts.Context > 0
		type lineRec struct {
			num  int
			text string
		}
		var (
			lineNum    int
			matchCount int

			// Bounded streaming context state (only used when grepMode=="content" && Context>0).
			// beforeRing keeps up to Context preceding lines; gapBuf keeps up to Context
			// non-matching lines AFTER trailing context so adjacent hunks (end+1 == nextStart)
			// still merge cleanly while keeping memory strictly O(Context).
			beforeRing     []lineRec
			gapBuf         []lineRec
			inHunk         bool
			hunkStart      int
			hunkEnd        int
			hunkMatches    []any
			hunkLines      []any
			hunkBytes      int
			afterRemaining int
		)
		maxHunkLines := max(64, opts.Context*4+16)

		flushHunk := func() bool {
			if !inHunk || len(hunkLines) == 0 {
				inHunk = false
				return true
			}
			hunk := map[string]any{
				"path":       dispFile,
				"startLine":  int64(hunkStart),
				"endLine":    int64(hunkEnd),
				"matchLines": hunkMatches,
				"lines":      hunkLines,
			}
			approx := hunkBytes
			inHunk = false
			hunkMatches = nil
			hunkLines = nil
			hunkBytes = 0
			afterRemaining = 0
			return addResultItem(hunk, approx)
		}

		appendHunkLine := func(num int, rawText string, isMatch bool) (ok bool, hitOutputCap bool) {
			clipped, cut := truncateUTF8Bytes(b.redactText(ctx, rawText), DefaultGrepMaxLineChars)
			if cut {
				res.TextTruncated = true
			}
			lineCost := len(clipped) + 24
			if !inHunk {
				baseCost := len(dispFile) + 64
				if outputBytes+baseCost+lineCost > maxOutputBytes {
					res.Truncated = true
					if res.TruncatedReason == "" {
						res.TruncatedReason = "maxOutput"
					}
					return false, true
				}
				inHunk = true
				hunkStart = num
				hunkEnd = num
				hunkBytes = baseCost
			} else if len(hunkLines) >= maxHunkLines || outputBytes+hunkBytes+lineCost > maxOutputBytes {
				if !flushHunk() {
					return false, true
				}
				baseCost := len(dispFile) + 64
				if outputBytes+baseCost+lineCost > maxOutputBytes {
					res.Truncated = true
					if res.TruncatedReason == "" {
						res.TruncatedReason = "maxOutput"
					}
					return false, true
				}
				inHunk = true
				hunkStart = num
				hunkEnd = num
				hunkBytes = baseCost
			}
			hunkEnd = num
			hunkLines = append(hunkLines, map[string]any{
				"line":  int64(num),
				"text":  clipped,
				"match": isMatch,
			})
			if isMatch {
				hunkMatches = append(hunkMatches, int64(num))
			}
			hunkBytes += lineCost
			return true, false
		}

		for scanner.Scan() {
			if ctx != nil {
				if cErr := ctx.Err(); cErr != nil {
					return cErr
				}
			}
			lineNum++
			line := scanner.Text()
			isMatch := matcher(line)

			if useContext {
				if isMatch {
					if !inHunk {
						for _, prev := range beforeRing {
							ok, _ := appendHunkLine(prev.num, prev.text, false)
							if !ok {
								return stopErr
							}
						}
					} else if len(gapBuf) > 0 {
						for _, g := range gapBuf {
							ok, _ := appendHunkLine(g.num, g.text, false)
							if !ok {
								return stopErr
							}
						}
						gapBuf = gapBuf[:0]
					}
					beforeRing = beforeRing[:0]
					ok, _ := appendHunkLine(lineNum, line, true)
					if !ok {
						return stopErr
					}
					afterRemaining = opts.Context
					continue
				}
				if inHunk {
					if afterRemaining > 0 {
						ok, _ := appendHunkLine(lineNum, line, false)
						if !ok {
							return stopErr
						}
						afterRemaining--
						continue
					}
					gapBuf = append(gapBuf, lineRec{num: lineNum, text: line})
					if len(gapBuf) > opts.Context {
						if !flushHunk() {
							return stopErr
						}
						// Carry the most recent Context lines from gapBuf into beforeRing.
						keep := gapBuf
						if len(keep) > opts.Context {
							keep = keep[len(keep)-opts.Context:]
						}
						beforeRing = append(beforeRing[:0], keep...)
						gapBuf = gapBuf[:0]
					}
					continue
				}
				if opts.Context > 0 {
					if len(beforeRing) >= opts.Context {
						copy(beforeRing, beforeRing[1:])
						beforeRing[len(beforeRing)-1] = lineRec{num: lineNum, text: line}
					} else {
						beforeRing = append(beforeRing, lineRec{num: lineNum, text: line})
					}
				}
				continue
			}

			if !isMatch {
				continue
			}
			matchCount++
			switch grepMode {
			case "files":
				if !addResultItem(dispFile, len(dispFile)+4) {
					return stopErr
				}
				return nil
			case "count":
				continue
			default: // content without context
				clipped, cut := truncateUTF8Bytes(b.redactText(ctx, line), DefaultGrepMaxLineChars)
				if cut {
					res.TextTruncated = true
				}
				entry := map[string]any{
					"path": dispFile,
					"line": int64(lineNum),
					"text": clipped,
				}
				if !addResultItem(entry, len(dispFile)+len(clipped)+32) {
					return stopErr
				}
			}
		}
		if err := scanner.Err(); err != nil {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			// Roll back partial hits & pagination counters from this failed file
			// and mark the result incomplete.
			res.Matches = res.Matches[:prevMatchesLen]
			seenItems = prevSeenItems
			outputBytes = prevOutputBytes
			res.TextTruncated = prevTextTruncated
			res.IOError = true
			res.Truncated = true
			if prevReason != "" {
				res.TruncatedReason = prevReason
			} else if !prevTruncated {
				res.TruncatedReason = "ioError"
			}
			return nil
		}

		if useContext && inHunk {
			if !flushHunk() {
				return stopErr
			}
		}

		if grepMode == "count" && matchCount > 0 {
			entry := map[string]any{
				"path":  dispFile,
				"count": int64(matchCount),
			}
			if !addResultItem(entry, len(dispFile)+24) {
				return stopErr
			}
			return nil
		}
		return nil
	}

	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			nrErr := newFSError(CodeEINVAL, "grep", safeDisplay, "", "cannot grep non-regular file", nil)
			rh.MarkFailed("invalid_argument", nrErr.Error(), nil)
			return GrepResult{}, nrErr
		}
		baseName := filepath.Base(absPath)
		relTarget := filepath.ToSlash(b.guard.DisplayPath(absPath, cwd))
		matchedGlob, gErr := matchesGrepGlobs(relTarget, baseName)
		if gErr != nil {
			if ctx != nil && ctx.Err() != nil {
				return GrepResult{}, ctx.Err()
			}
			mapped := mapOSError(gErr, "grep", safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return GrepResult{}, mapped
		}
		if !matchedGlob {
			rh.MarkCompleted(nil, nil)
			return res, nil
		}
		if err := scanFile(absPath, info.Size()); err != nil && !errors.Is(err, stopErr) {
			if ctx != nil && ctx.Err() != nil {
				return GrepResult{}, ctx.Err()
			}
			mapped := mapOSError(err, "grep", safeDisplay, "")
			rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
			return GrepResult{}, mapped
		}
		rh.MarkCompleted(nil, nil)
		return res, nil
	}

	// Recursive directory walk with .gitignore stack & PathGuard sensitive-path skipping.
	var giStack *pathguard.GitignoreStack
	if !opts.NoIgnore {
		giStack = pathguard.LoadAncestorGitignores(b.guard, absPath)
	}

	var walkDir func(dir string) error
	walkDir = func(dir string) error {
		if ctx != nil {
			if cErr := ctx.Err(); cErr != nil {
				return cErr
			}
		}
		pushed := false
		if giStack != nil {
			pushed = giStack.PushDir(b.guard, dir)
			if pushed {
				defer giStack.Pop()
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			res.IOError = true
			return nil
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int {
			return strings.Compare(a.Name(), b.Name())
		})
		for _, ent := range entries {
			name := ent.Name()
			childAbs := filepath.Join(dir, name)
			isDir := ent.IsDir()

			// Always skip .git internals and PathGuard-sensitive entries!
			if name == ".git" {
				res.SkippedIgnored++
				continue
			}
			if !b.guard.EntryAllowed(childAbs, ent) || b.guard.IsSensitiveForTraversal(childAbs) {
				res.SkippedIgnored++
				continue
			}
			if !opts.NoIgnore {
				if isDir && name == "node_modules" {
					res.SkippedIgnored++
					continue
				}
				if giStack != nil && giStack.IsIgnored(childAbs, isDir) {
					res.SkippedIgnored++
					continue
				}
			}

			if isDir {
				if err := walkDir(childAbs); err != nil {
					return err
				}
				continue
			}
			if !ent.Type().IsRegular() {
				continue
			}
			if len(globPatterns) > 0 {
				rel, err := filepath.Rel(absPath, childAbs)
				if err != nil {
					continue
				}
				matchedGlob, gErr := matchesGrepGlobs(filepath.ToSlash(rel), name)
				if gErr != nil {
					return gErr
				}
				if !matchedGlob {
					continue
				}
			}
			fInfo, err := ent.Info()
			if err != nil {
				res.IOError = true
				continue
			}
			if err := scanFile(childAbs, fInfo.Size()); err != nil {
				return err
			}
		}
		return nil
	}

	if err := walkDir(absPath); err != nil && !errors.Is(err, stopErr) {
		if ctx != nil && ctx.Err() != nil {
			return GrepResult{}, ctx.Err()
		}
		mapped := mapOSError(err, "grep", safeDisplay, "")
		rh.MarkFailed(receiptErrorCategory(mapped, "io_error"), mapped.Error(), nil)
		return GrepResult{}, mapped
	}

	rh.MarkCompleted(nil, nil)
	return res, nil
}

// BuildDoroEditModule constructs the optional `doro/edit` native module backed
// strictly by Backend's unified safety stack (never attached onto node:fs).
func BuildDoroEditModule(b *Backend) map[string]any {
	return map[string]any{
		"edit": mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "doro/edit.edit",
			Description:    "await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? }) -> { path, replacements, version, additions, deletions, diff, diffTruncated, dryRun? }",
			CaptureContext: b.captureCWD,
		}, func(ctx context.Context, args []any) (any, error) {
			if len(args) < 2 {
				return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", "", "", "edit requires path and options; usage: await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? }) or await edit(path, target, replacement, opts?)", nil))
			}
			rawPath, ok := args[0].(string)
			if !ok {
				return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", "", "", "edit path must be a string; usage: await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? })", nil))
			}
			var opts EditOptions
			parseOptBool := func(m map[string]any, key string) (bool, error) {
				raw, exists := m[key]
				if !exists || raw == nil {
					return false, nil
				}
				v, ok := raw.(bool)
				if !ok {
					return false, newFSError(CodeInvalidArgType, "edit", rawPath, "", fmt.Sprintf("edit option %q must be a boolean", key), nil)
				}
				return v, nil
			}
			parseOptStr := func(m map[string]any, key string) (string, error) {
				raw, exists := m[key]
				if !exists || raw == nil {
					return "", nil
				}
				v, ok := raw.(string)
				if !ok {
					return "", newFSError(CodeInvalidArgType, "edit", rawPath, "", fmt.Sprintf("edit option %q must be a string", key), nil)
				}
				return v, nil
			}
			parseReqStr := func(m map[string]any, key, label string) (string, error) {
				raw, exists := m[key]
				if !exists || raw == nil {
					return "", newFSError(CodeInvalidArgType, "edit", rawPath, "", fmt.Sprintf("%s.%s is required and must be a string", label, key), nil)
				}
				v, ok := raw.(string)
				if !ok {
					return "", newFSError(CodeInvalidArgType, "edit", rawPath, "", fmt.Sprintf("%s.%s must be a string", label, key), nil)
				}
				return v, nil
			}
			if m, isObj := args[1].(map[string]any); isObj {
				var err error
				if opts.ExpectedVersion, err = parseOptStr(m, "expectedVersion"); err != nil {
					return nil, encodeWireError(err)
				}
				if opts.DryRun, err = parseOptBool(m, "dryRun"); err != nil {
					return nil, encodeWireError(err)
				}
				if rawEdits, hasEdits := m["edits"]; hasEdits && rawEdits != nil {
					editSlice, ok := rawEdits.([]any)
					if !ok {
						return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", rawPath, "", "edit option \"edits\" must be an array", nil))
					}
					if len(editSlice) == 0 {
						return nil, encodeWireError(newFSError(CodeEINVAL, "edit", rawPath, "", "edit option \"edits\" must be a non-empty array", nil))
					}
					for i, item := range editSlice {
						hm, ok := item.(map[string]any)
						if !ok {
							return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", rawPath, "", fmt.Sprintf("edits[%d] must be an object", i), nil))
						}
						label := fmt.Sprintf("edits[%d]", i)
						tStr, err := parseReqStr(hm, "target", label)
						if err != nil {
							return nil, encodeWireError(err)
						}
						rStr, err := parseReqStr(hm, "replacement", label)
						if err != nil {
							return nil, encodeWireError(err)
						}
						rAll, err := parseOptBool(hm, "replaceAll")
						if err != nil {
							return nil, encodeWireError(err)
						}
						opts.Edits = append(opts.Edits, EditHunk{Target: tStr, Replacement: rStr, ReplaceAll: rAll})
					}
				} else {
					if opts.Target, err = parseReqStr(m, "target", "edit"); err != nil {
						return nil, encodeWireError(err)
					}
					if opts.Replacement, err = parseReqStr(m, "replacement", "edit"); err != nil {
						return nil, encodeWireError(err)
					}
					if opts.ReplaceAll, err = parseOptBool(m, "replaceAll"); err != nil {
						return nil, encodeWireError(err)
					}
				}
			} else if len(args) >= 3 {
				tStr, ok1 := args[1].(string)
				rStr, ok2 := args[2].(string)
				if !ok1 || !ok2 {
					return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", rawPath, "", "target and replacement must be strings", nil))
				}
				opts.Target = tStr
				opts.Replacement = rStr
				if len(args) >= 4 && args[3] != nil {
					m, ok := args[3].(map[string]any)
					if !ok {
						return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", rawPath, "", "edit options must be an object", nil))
					}
					var err error
					if opts.ReplaceAll, err = parseOptBool(m, "replaceAll"); err != nil {
						return nil, encodeWireError(err)
					}
					if opts.ExpectedVersion, err = parseOptStr(m, "expectedVersion"); err != nil {
						return nil, encodeWireError(err)
					}
					if opts.DryRun, err = parseOptBool(m, "dryRun"); err != nil {
						return nil, encodeWireError(err)
					}
				}
			} else {
				return nil, encodeWireError(newFSError(CodeInvalidArgType, "edit", rawPath, "", "second argument must be options object or (target, replacement); usage: await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? }) or await edit(path, target, replacement, opts?)", nil))
			}

			res, err := b.Edit(ctx, rawPath, opts)
			if err != nil {
				return nil, encodeWireError(err)
			}
			out := map[string]any{
				"path":          res.Path,
				"replacements":  int64(res.Replacements),
				"version":       res.Version,
				"additions":     int64(res.Additions),
				"deletions":     int64(res.Deletions),
				"diff":          res.Diff,
				"diffTruncated": res.DiffTruncated,
			}
			if res.DryRun {
				out["dryRun"] = true
			}
			return out, nil
		}),
	}
}

// BuildDoroGrepModule constructs the optional `doro/grep` native module backed
// strictly by Backend's unified safety stack (never attached onto node:fs).
func BuildDoroGrepModule(b *Backend) map[string]any {
	return map[string]any{
		"grep": mode.NewHostFunc(mode.HostFuncOptions{
			Name:           "doro/grep.grep",
			Description:    "await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason? }",
			CaptureContext: b.captureCWD,
		}, func(ctx context.Context, args []any) (any, error) {
			if len(args) < 1 {
				return nil, encodeWireError(newFSError(CodeInvalidArgType, "grep", "", "", "grep requires pattern; usage: await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?)", nil))
			}
			pattern, ok := args[0].(string)
			if !ok {
				return nil, encodeWireError(newFSError(CodeInvalidArgType, "grep", "", "", "grep pattern must be a string; usage: await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?)", nil))
			}
			var opts GrepOptions
			if len(args) >= 2 && args[1] != nil {
				m, ok := args[1].(map[string]any)
				if !ok {
					return nil, encodeWireError(newFSError(CodeInvalidArgType, "grep", "", "", "grep opts must be an object; usage: await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?)", nil))
				}
				if v, ok := m["path"].(string); ok {
					opts.Path = v
				}
				if v, ok := m["glob"].(string); ok {
					opts.Glob = v
				}
				if v, ok := m["regex"].(bool); ok {
					opts.Regex = v
				}
				if v, ok := m["ignoreCase"].(bool); ok {
					opts.IgnoreCase = v
				}
				if v, ok := m["caseInsensitive"].(bool); ok && v {
					opts.IgnoreCase = true
				}
				if v, ok := m["noIgnore"].(bool); ok {
					opts.NoIgnore = v
				}
				if v, ok := m["mode"].(string); ok {
					opts.Mode = v
				}
				if n, ok := toInt64Arg(m["context"]); ok {
					opts.Context = int(n)
				}
				if n, ok := toInt64Arg(m["limit"]); ok {
					opts.Limit = int(n)
				}
				if n, ok := toInt64Arg(m["maxMatches"]); ok && opts.Limit == 0 {
					opts.Limit = int(n)
				}
				if n, ok := toInt64Arg(m["offset"]); ok {
					opts.Offset = int(n)
				}
			}

			res, err := b.Grep(ctx, pattern, opts)
			if err != nil {
				return nil, encodeWireError(err)
			}
			out := map[string]any{
				"mode":            res.Mode,
				"matches":         res.Matches,
				"offset":          int64(res.Offset),
				"truncated":       res.Truncated,
				"scannedFiles":    int64(res.ScannedFiles),
				"skippedIgnored":  int64(res.SkippedIgnored),
				"skippedBinary":   int64(res.SkippedBinary),
				"skippedOversize": int64(res.SkippedOversize),
			}
			if res.TruncatedReason != "" {
				out["truncatedReason"] = res.TruncatedReason
			}
			if res.TextTruncated {
				out["textTruncated"] = true
			}
			if res.IOError {
				out["ioError"] = true
			}

			var sw *mode.SourceWarning
			if res.Truncated || res.IOError || res.TextTruncated {
				reason := res.TruncatedReason
				if reason == "" && res.IOError {
					reason = "ioError"
				}
				if reason == "" && res.TextTruncated {
					reason = "textTruncated"
				}
				nextOff := 0
				hint := "Narrow path/glob or pass higher limit."
				if res.IOError {
					// When earlier files failed to read, pagination offsets are
					// unstable after access is restored; disable NextOffset.
					hint = "Some files could not be read; restore access and retry from offset 0 to replace partial results."
				} else if reason == "maxMatches" {
					nextOff = res.Offset + len(res.Matches)
					hint = fmt.Sprintf("Retry with offset: %d or narrow path/glob.", nextOff)
				}
				sw = &mode.SourceWarning{
					Source:     "doro/grep",
					Reason:     reason,
					Truncated:  res.Truncated,
					NextOffset: nextOff,
					Hint:       hint,
				}
			}
			return mode.HostResult{Value: out, SourceWarning: sw}, nil
		}),
	}
}

const (
	// InternalEditBridgeModuleName is the private native bridge for doro/edit.
	InternalEditBridgeModuleName = "doro/internal/edit"
	// InternalGrepBridgeModuleName is the private native bridge for doro/grep.
	InternalGrepBridgeModuleName = "doro/internal/grep"
)

// IsReservedInternalModule reports whether name is a private fsbackend bridge module.
func IsReservedInternalModule(name string) bool {
	switch strings.TrimSpace(name) {
	case InternalBridgeModuleName, InternalEditBridgeModuleName, InternalGrepBridgeModuleName:
		return true
	default:
		return false
	}
}

// RegisterDoroHelperWrappers mounts the JS wrapper packages for `doro/grep`
// (when access >= FSRead) and `doro/edit` (when access >= FSReadWrite) without
// exposing their private native bridges on reg (callers using an overlay serve
// InternalGrepBridgeModuleName / InternalEditBridgeModuleName privately).
func RegisterDoroHelperWrappers(reg *mode.StaticRegistry, access capstate.FSAccess) error {
	if reg == nil {
		return fmt.Errorf("fsbackend: nil StaticRegistry")
	}
	if access < capstate.FSRead {
		return nil
	}
	var exportsParts []string
	if access >= capstate.FSRead {
		grepHelp := &mode.PackageHelp{
			Summary: "governed .gitignore-aware streaming search (doro/grep)",
			Detail: `const { grep } = await import("doro/grep") // or require("doro/grep")
await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason?, scannedFiles }
Modes: "content" (default), "files", "count". Respects .gitignore and skips binary/PathGuard-protected files.
Example: await grep("TODO", { glob: "**/*.go", limit: 50 })`,
			Members: map[string]string{
				"grep": "await grep(pattern, { path?, glob?, regex?, ignoreCase?, context?, mode?, limit?, offset?, noIgnore? }?) -> { mode, matches, offset, truncated, truncatedReason?, scannedFiles }",
			},
		}
		if err := reg.RegisterSourceWithHelp("/node_modules/doro/grep.js", []byte(doroGrepWrapperJS), grepHelp); err != nil {
			return err
		}
		exportsParts = append(exportsParts, `"./grep":"./grep.js"`)
	}
	if access >= capstate.FSReadWrite {
		editHelp := &mode.PackageHelp{
			Summary: "governed atomic multi-hunk file editor (doro/edit)",
			Detail: `const { edit } = await import("doro/edit") // or require("doro/edit")
await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? }) -> { path, replacements, version, additions, deletions, diff, diffTruncated, dryRun? }
Shorthand: await edit(path, target, replacement, { replaceAll?, expectedVersion?, dryRun? }?)
Rejects 0-match (ERR_DORO_EDIT_NO_MATCH) and ambiguous multi-match (ERR_DORO_EDIT_AMBIGUOUS); preserves BOM/CRLF and tracks edits for session.diff()/session.undo().
Example: await edit("src/app.ts", { target: "v = 1", replacement: "v = 2" })`,
			Members: map[string]string{
				"edit": "await edit(path, { target, replacement, replaceAll?, edits?, expectedVersion?, dryRun? }) -> { path, replacements, version, additions, deletions, diff, diffTruncated, dryRun? }",
			},
		}
		if err := reg.RegisterSourceWithHelp("/node_modules/doro/edit.js", []byte(doroEditWrapperJS), editHelp); err != nil {
			return err
		}
		exportsParts = append(exportsParts, `"./edit":"./edit.js"`)
	}
	pkgJSON := `{"exports":{` + strings.Join(exportsParts, ",") + `}}`
	return reg.RegisterSource("/node_modules/doro/package.json", []byte(pkgJSON))
}

// RegisterDoroHelperModules mounts optional `doro/grep` (when FSAccess >= FSRead)
// and `doro/edit` (when FSAccess == FSReadWrite) onto reg as distinct helper
// modules (strictly separate from node:fs) wrapped with JS error decoding so
// caught JS errors carry structured .code, .errno, .syscall, and .path.
func RegisterDoroHelperModules(reg *mode.StaticRegistry, b *Backend) error {
	if reg == nil {
		return fmt.Errorf("fsbackend: nil StaticRegistry")
	}
	if b == nil {
		return fmt.Errorf("fsbackend: nil Backend")
	}
	if b.fsAccess < capstate.FSRead {
		return nil
	}
	if b.fsAccess >= capstate.FSRead {
		if err := reg.RegisterNative(InternalGrepBridgeModuleName, BuildDoroGrepModule(b)); err != nil {
			return err
		}
	}
	if b.fsAccess >= capstate.FSReadWrite {
		if err := reg.RegisterNative(InternalEditBridgeModuleName, BuildDoroEditModule(b)); err != nil {
			return err
		}
	}
	return RegisterDoroHelperWrappers(reg, b.fsAccess)
}

const doroHelperErrorDecodeJS = `"use strict";
const ERR_PREFIX = "__DORO_FS_ERR__:";
function cleanArgs(rawArgs) {
  const out = Array.prototype.slice.call(rawArgs);
  while (out.length > 0 && out[out.length - 1] === undefined) out.pop();
  for (let i = 0; i < out.length; i++) {
    if (out[i] === undefined) out[i] = null;
  }
  return out;
}
function decodeError(err) {
  if (!err) return err;
  const msg = String(err.message || err);
  const idx = msg.indexOf(ERR_PREFIX);
  if (idx < 0) return err;
  const tail = msg.slice(idx + ERR_PREFIX.length);
  const end = tail.lastIndexOf("}");
  if (end < 0) return err;
  try {
    const info = JSON.parse(tail.slice(0, end + 1));
    const e = info.code === "ERR_INVALID_ARG_TYPE" ? new TypeError(info.message) : new Error(info.message);
    e.code = info.code;
    if (typeof info.errno === "number" && info.errno !== 0) e.errno = info.errno;
    if (info.syscall) e.syscall = info.syscall;
    if (info.path) e.path = info.path;
    if (info.dest) e.dest = info.dest;
    return e;
  } catch (_) {
    return err;
  }
}
`

const doroEditWrapperJS = doroHelperErrorDecodeJS + `
const raw = require("doro/internal/edit");
async function edit() {
  try {
    return await raw.edit.apply(null, cleanArgs(arguments));
  } catch (e) {
    throw decodeError(e);
  }
}
module.exports = { edit };
`

const doroGrepWrapperJS = doroHelperErrorDecodeJS + `
const raw = require("doro/internal/grep");
async function grep() {
  try {
    return await raw.grep.apply(null, cleanArgs(arguments));
  } catch (e) {
    throw decodeError(e);
  }
}
module.exports = { grep };
`
