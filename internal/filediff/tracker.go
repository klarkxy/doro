package filediff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// DefaultMaxSnapshotBytes caps pre-edit undo snapshots per file (4 MiB).
	DefaultMaxSnapshotBytes = 4 * 1024 * 1024
	// DefaultMaxTotalSnapshotBytes caps total undo snapshots per session (32 MiB).
	DefaultMaxTotalSnapshotBytes = 32 * 1024 * 1024

	gitStatusTimeout      = 2 * time.Second
	statGranularityWindow = 2 * time.Second
)

var (
	// ErrConcurrentModification signals the file on disk diverged from the
	// expected or previously read/written version in this session.
	ErrConcurrentModification = errors.New("filediff: file changed on disk since last read; re-read before editing")
	// ErrBinaryFile signals a text edit was attempted on a binary file.
	ErrBinaryFile = errors.New("filediff: cannot text-edit binary file")
	// ErrUndoNotTracked signals Undo was called for a file not edited in this task.
	ErrUndoNotTracked = errors.New("filediff: file was not modified in the current task")
	// ErrUndoConflict signals the file changed on disk after doro's edit; undo
	// refuses to overwrite subsequent user or external command modifications.
	ErrUndoConflict = errors.New("filediff: file changed externally after doro's edit; refusing to overwrite user changes")
	// ErrUndoSnapshotTooLarge signals the pre-edit file exceeded the snapshot cap.
	ErrUndoSnapshotTooLarge = errors.New("filediff: pre-edit snapshot exceeded size cap; manual revert required")
)

// GitState classifies a file's repository status BEFORE doro's first edit in the task.
type GitState string

const (
	GitStateNonGit    GitState = "non_git"
	GitStateClean     GitState = "clean"
	GitStateStaged    GitState = "staged"
	GitStateUnstaged  GitState = "unstaged"
	GitStateBoth      GitState = "staged_and_unstaged"
	GitStateUntracked GitState = "untracked"
	GitStateUnknown   GitState = "unknown"
)

// FileDiff summarizes current-task changes to a single file for TUI, Desktop GUI,
// ACP, and MCP consumers.
type FileDiff struct {
	ID             string   `json:"id"`
	Path           string   `json:"path"`
	ChangeType     string   `json:"change_type"` // "created" | "modified" | "deleted"
	PreTaskGit     GitState `json:"pre_task_git,omitempty"`
	Additions      int      `json:"additions"`
	Deletions      int      `json:"deletions"`
	Binary         bool     `json:"binary,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
	Unified        string   `json:"unified,omitempty"`
	OldVersion     string   `json:"old_version,omitempty"`
	NewVersion     string   `json:"new_version,omitempty"`
	CanUndo        bool     `json:"can_undo"`
	UndoBlockedWhy string   `json:"undo_blocked_why,omitempty"`
	ExternalDrift  bool     `json:"external_drift,omitempty"`
}

// UndoResult reports the outcome of a verified conflict-checked Undo call.
type UndoResult struct {
	Path       string `json:"path"`
	Action     string `json:"action"` // "restored" | "removed_created_file"
	NewVersion string `json:"new_version,omitempty"`
}

// TrackerOptions configures optional size bounds and secret scrubbing on a Tracker.
type TrackerOptions struct {
	MaxSnapshotBytes      int
	MaxTotalSnapshotBytes int
	MaxDiffLines          int
	MaxDiffBytes          int
	ExtraSecretNames      []string
}

type pendingBaseline struct {
	absPath          string
	displayPath      string
	preTaskGit       GitState
	existed          bool
	perm             fs.FileMode
	raw              []byte
	version          string
	snapshotTooLarge bool
}

type trackedFile struct {
	id                 string
	absPath            string
	canonicalDir       string
	displayPath        string
	preTaskGit         GitState
	baselineCaptured   bool
	baselineExisted    bool
	baselinePerm       fs.FileMode
	baselineRaw        []byte
	baselineVersion    string
	snapshotTooLarge   bool
	hadExternalDrift   bool
	lastChangeType     string
	lastWrittenHash    string
	lastWrittenDeleted bool
	lastVersion        string
	hasWrittenStat     bool
	lastWrittenInfo    os.FileInfo
	lastWrittenSize    int64
	lastWrittenMode    fs.FileMode
	lastWrittenMtime   time.Time
	lastWrittenAt      time.Time
	diff               FileDiff
}

// Tracker tracks read versions, pre-task baselines (preserving pre-existing
// staged/unstaged/untracked user edits and non-Git directories), current-task
// bounded unified diffs, external drift, and conflict-checked undo per session.
type Tracker struct {
	mu               sync.Mutex
	guard            *pathguard.PathGuard
	scrubber         *secrets.SecretScrubber
	extraSecretNames []string
	maxSnapBytes     int
	maxTotalSnap     int
	maxDiffLines     int
	maxDiffBytes     int

	nextID         int
	totalSnapBytes int
	lastReadVer    map[string]string
	pending        map[string]*pendingBaseline
	files          map[string]*trackedFile
	removedDirs    map[string]fs.FileMode
	order          []string
	nowFunc        func() time.Time
}

// NewTracker constructs a per-session Tracker with default bounds.
func NewTracker(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber) *Tracker {
	return NewTrackerWithOptions(guard, scrubber, TrackerOptions{})
}

// NewTrackerWithOptions constructs a per-session Tracker with custom bounds.
func NewTrackerWithOptions(guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, opts TrackerOptions) *Tracker {
	maxSnap := opts.MaxSnapshotBytes
	if maxSnap <= 0 {
		maxSnap = DefaultMaxSnapshotBytes
	}
	maxTotal := opts.MaxTotalSnapshotBytes
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalSnapshotBytes
	}
	maxLines := opts.MaxDiffLines
	if maxLines <= 0 {
		maxLines = DefaultMaxDiffLines
	}
	maxBytes := opts.MaxDiffBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}
	return &Tracker{
		guard:            guard,
		scrubber:         scrubber,
		extraSecretNames: slices.Clone(opts.ExtraSecretNames),
		maxSnapBytes:     maxSnap,
		maxTotalSnap:     maxTotal,
		maxDiffLines:     maxLines,
		maxDiffBytes:     maxBytes,
		lastReadVer:      make(map[string]string),
		pending:          make(map[string]*pendingBaseline),
		files:            make(map[string]*trackedFile),
		removedDirs:      make(map[string]fs.FileMode),
	}
}

// RecordRemovedDir records a directory removed by an authorized recursive
// removal in this task alongside its pre-removal permissions so Undo may
// safely recreate ONLY task-removed directories with their original (or
// conservative 0700) mode rather than recreating externally moved parents.
func (t *Tracker) RecordRemovedDir(absDir string, perm fs.FileMode) {
	if t == nil || strings.TrimSpace(absDir) == "" {
		return
	}
	key := canonicalTrackKey(absDir)
	mode := perm.Perm()
	if mode == 0 {
		mode = 0o700
	}
	t.mu.Lock()
	if t.removedDirs == nil {
		t.removedDirs = make(map[string]fs.FileMode)
	}
	t.removedDirs[key] = mode
	t.mu.Unlock()
}

// RecordRead records the latest content version observed by fs.read for absPath.
func (t *Tracker) RecordRead(absPath, displayPath, version string) {
	if t == nil || absPath == "" || version == "" {
		return
	}
	key := canonicalTrackKey(absPath)
	t.mu.Lock()
	t.lastReadVer[key] = version
	t.mu.Unlock()
}

// HasKnownVersion reports whether this tracker has previously recorded a read
// or written version for absPath.
func (t *Tracker) HasKnownVersion(absPath string) bool {
	if t == nil || absPath == "" {
		return false
	}
	key := canonicalTrackKey(absPath)
	t.mu.Lock()
	known, ok := t.lastReadVer[key]
	t.mu.Unlock()
	return ok && known != ""
}

// CheckPrecondition validates optimistic concurrency before modifying absPath.
// If expectedVersion is supplied, actual disk version must match it.
// Even when expectedVersion is empty, if this session previously read or wrote
// absPath, disk contents must still match that last known version.
func (t *Tracker) CheckPrecondition(absPath, expectedVersion string, currentRaw []byte, exists bool) error {
	actual := "missing"
	if exists {
		actual = VersionOf(currentRaw)
	}
	return t.CheckPreconditionVersion(absPath, expectedVersion, actual)
}

// CheckPreconditionVersion validates optimistic concurrency against a
// precomputed version token (such as a streamed version for >32 MiB files or
// "missing" when the file does not exist).
func (t *Tracker) CheckPreconditionVersion(absPath, expectedVersion, actualVersion string) error {
	actual := strings.TrimSpace(actualVersion)
	if actual == "" {
		actual = "missing"
	}
	expected := strings.TrimSpace(expectedVersion)
	if expected != "" {
		if actual != expected {
			return fmt.Errorf("%w (expected %s, current %s)", ErrConcurrentModification, expected, actual)
		}
		return nil
	}
	if t == nil || absPath == "" {
		return nil
	}
	key := canonicalTrackKey(absPath)
	t.mu.Lock()
	known, ok := t.lastReadVer[key]
	t.mu.Unlock()
	if ok && known != "" && actual != known {
		return fmt.Errorf("%w (last seen %s, current %s)", ErrConcurrentModification, known, actual)
	}
	return nil
}

// CaptureBaselineOnce stages the pre-task state of absPath before a mutation
// attempt. Staged baselines are promoted into committed tracking only when
// RecordMutation succeeds; if a first write fails, no tracked record is
// published and a later attempt refreshes the staged baseline from live disk.
// Once a file has a committed baseline, subsequent calls are no-ops.
func (t *Tracker) CaptureBaselineOnce(absPath, displayPath string, raw []byte, perm fs.FileMode, existed bool, gitState GitState) {
	if t == nil || absPath == "" {
		return
	}
	key := canonicalTrackKey(absPath)

	t.mu.Lock()
	defer t.mu.Unlock()

	if existing, committed := t.files[key]; committed && existing.baselineCaptured {
		return
	}
	mode := perm.Perm()
	if mode == 0 {
		mode = 0o644
	}
	pb := &pendingBaseline{
		absPath:     absPath,
		displayPath: displayPath,
		preTaskGit:  gitState,
		existed:     existed,
		perm:        mode,
	}
	if existed {
		pb.version = VersionOf(raw)
		if len(raw) <= t.maxSnapBytes && t.totalSnapBytes+len(raw) <= t.maxTotalSnap {
			pb.raw = bytes.Clone(raw)
		} else {
			pb.snapshotTooLarge = true
		}
	} else {
		pb.version = "missing"
	}
	if t.pending == nil {
		t.pending = make(map[string]*pendingBaseline)
	}
	t.pending[key] = pb
}

// CaptureBaselineWithoutSnapshot stages a pre-task baseline for an existing
// file whose contents exceed the snapshot cap or batch budget, recording its
// real version and marking it non-undoable without allocating or passing
// synthetic placeholder bytes.
func (t *Tracker) CaptureBaselineWithoutSnapshot(absPath, displayPath, actualVersion string, perm fs.FileMode, gitState GitState) {
	if t == nil || absPath == "" {
		return
	}
	key := canonicalTrackKey(absPath)

	t.mu.Lock()
	defer t.mu.Unlock()

	if existing, committed := t.files[key]; committed && existing.baselineCaptured {
		return
	}
	mode := perm.Perm()
	if mode == 0 {
		mode = 0o644
	}
	ver := strings.TrimSpace(actualVersion)
	if ver == "" {
		ver = "unknown"
	}
	if t.pending == nil {
		t.pending = make(map[string]*pendingBaseline)
	}
	t.pending[key] = &pendingBaseline{
		absPath:          absPath,
		displayPath:      displayPath,
		preTaskGit:       gitState,
		existed:          true,
		perm:             mode,
		version:          ver,
		snapshotTooLarge: true,
	}
}

// DiscardPendingBaseline drops any uncommitted staged baseline for absPath
// without affecting already-committed tracked records.
func (t *Tracker) DiscardPendingBaseline(absPath string) {
	if t == nil || absPath == "" {
		return
	}
	key := canonicalTrackKey(absPath)
	t.mu.Lock()
	delete(t.pending, key)
	t.mu.Unlock()
}

// RecordMutation records an authorized write/edit/remove mutation, updates the
// cumulative task diff against the pre-task baseline, and returns the updated FileDiff.
func (t *Tracker) RecordMutation(absPath, displayPath, changeType string, oldRaw, newRaw []byte, newVersion string) FileDiff {
	if t == nil || absPath == "" {
		res := ComputeUnifiedDiff(displayPath, oldRaw, newRaw, DiffOptions{})
		return FileDiff{
			Path:       displayPath,
			ChangeType: changeType,
			Additions:  res.Additions,
			Deletions:  res.Deletions,
			Binary:     res.Binary,
			Truncated:  res.Truncated,
			Unified:    res.Unified,
			NewVersion: newVersion,
		}
	}

	key := canonicalTrackKey(absPath)

	t.mu.Lock()
	defer t.mu.Unlock()

	tf, alreadyCommitted := t.files[key]
	if !alreadyCommitted {
		tf = t.ensureTrackedLocked(key, absPath, displayPath)
		pb := t.pending[key]
		delete(t.pending, key)

		pbMatches := pb != nil
		if pbMatches {
			if !pb.existed && (len(oldRaw) > 0 || changeType != "created") {
				pbMatches = false
			} else if pb.existed && !pb.snapshotTooLarge && !bytes.Equal(pb.raw, oldRaw) {
				pbMatches = false
			}
		}

		tf.baselineCaptured = true
		if pbMatches {
			if displayPath == "" && pb.displayPath != "" {
				tf.displayPath = pb.displayPath
			}
			tf.baselineExisted = pb.existed
			tf.baselinePerm = pb.perm
			tf.preTaskGit = pb.preTaskGit
			tf.baselineVersion = pb.version
			if pb.existed {
				if !pb.snapshotTooLarge && len(pb.raw) <= t.maxSnapBytes && t.totalSnapBytes+len(pb.raw) <= t.maxTotalSnap {
					tf.baselineRaw = pb.raw
					t.totalSnapBytes += len(pb.raw)
				} else {
					tf.snapshotTooLarge = true
				}
			}
		} else {
			tf.baselineExisted = len(oldRaw) > 0 || changeType != "created"
			tf.baselinePerm = 0o644
			if pb != nil && pb.preTaskGit != "" {
				tf.preTaskGit = pb.preTaskGit
			}
			if tf.baselineExisted {
				tf.baselineVersion = VersionOf(oldRaw)
				if len(oldRaw) <= t.maxSnapBytes && t.totalSnapBytes+len(oldRaw) <= t.maxTotalSnap {
					tf.baselineRaw = bytes.Clone(oldRaw)
					t.totalSnapBytes += len(oldRaw)
				} else {
					tf.snapshotTooLarge = true
				}
			} else {
				tf.baselineVersion = "missing"
			}
		}
	} else {
		if displayPath != "" {
			tf.displayPath = displayPath
		}
		// Detect external edits between our previous write and this mutation so
		// re-reading external drift and editing again never clears ExternalDrift
		// or allows Undo to wipe out the user's mid-task changes.
		if tf.lastWrittenDeleted {
			if changeType != "created" || len(oldRaw) > 0 {
				tf.hadExternalDrift = true
			}
		} else if tf.lastWrittenHash != "" {
			if changeType == "created" || HashOf(oldRaw) != tf.lastWrittenHash {
				tf.hadExternalDrift = true
			}
		}
	}

	// Determine net change type relative to pre-task baseline.
	netChange := changeType
	if changeType == "deleted" {
		tf.lastWrittenDeleted = true
		tf.lastWrittenHash = ""
		tf.lastVersion = "missing"
		tf.clearWrittenStat()
		t.lastReadVer[key] = "missing"
	} else {
		tf.lastWrittenDeleted = false
		tf.lastWrittenHash = HashOf(newRaw)
		if newVersion == "" {
			newVersion = VersionOf(newRaw)
		}
		tf.lastVersion = newVersion
		t.lastReadVer[key] = newVersion
		if lfi, err := os.Lstat(tf.absPath); err == nil && lfi.Mode().IsRegular() && lfi.Size() == int64(len(newRaw)) {
			tf.hasWrittenStat = true
			tf.lastWrittenInfo = lfi
			tf.lastWrittenSize = lfi.Size()
			tf.lastWrittenMode = lfi.Mode()
			tf.lastWrittenMtime = lfi.ModTime()
			tf.lastWrittenAt = t.now()
		} else {
			tf.clearWrittenStat()
		}
		if !tf.baselineExisted {
			netChange = "created"
		} else {
			netChange = "modified"
		}
	}
	if tf.canonicalDir == "" {
		tf.canonicalDir = evalCanonicalDir(tf.absPath)
	}
	tf.lastChangeType = netChange

	var diffRes UnifiedDiffResult
	if tf.snapshotTooLarge {
		diffRes = UnifiedDiffResult{
			Binary:    changeType != "deleted" && IsBinary(newRaw),
			Truncated: true,
		}
	} else {
		var baseBytes []byte
		if tf.baselineExisted {
			baseBytes = tf.baselineRaw
		}
		diffRes = ComputeUnifiedDiff(tf.displayPath, baseBytes, newRaw, DiffOptions{
			MaxLines: t.maxDiffLines,
			MaxBytes: t.maxDiffBytes,
			Redactor: t.scrubber,
		})
	}

	safePath := tf.displayPath
	if t.scrubber != nil {
		safePath = t.scrubber.RedactOverlapping(safePath)
	}

	canUndo := !tf.snapshotTooLarge && !tf.hadExternalDrift
	blockedWhy := ""
	if tf.snapshotTooLarge {
		blockedWhy = "pre-edit snapshot exceeded size cap"
	} else if tf.hadExternalDrift {
		blockedWhy = "file modified externally between edits; manual revert required to preserve user changes"
	}

	tf.diff = FileDiff{
		ID:             tf.id,
		Path:           safePath,
		ChangeType:     netChange,
		PreTaskGit:     tf.preTaskGit,
		Additions:      diffRes.Additions,
		Deletions:      diffRes.Deletions,
		Binary:         diffRes.Binary,
		Truncated:      diffRes.Truncated,
		Unified:        diffRes.Unified,
		OldVersion:     tf.baselineVersion,
		NewVersion:     tf.lastVersion,
		CanUndo:        canUndo,
		UndoBlockedWhy: blockedWhy,
		ExternalDrift:  tf.hadExternalDrift,
	}
	return tf.diff
}

// ListChangesMetadata returns all current-task modified files in deterministic
// tracking order directly from in-memory metadata without performing any disk
// reads, symlink resolution, PathGuard checks, or hashing.
func (t *Tracker) ListChangesMetadata() []FileDiff {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	out := make([]FileDiff, 0, len(t.order))
	for _, key := range t.order {
		if tf, ok := t.files[key]; ok {
			out = append(out, tf.diff)
		}
	}
	t.mu.Unlock()
	return out
}

// ListChanges returns all current-task modified files in deterministic tracking
// order, re-verifying each file against current disk state to flag ExternalDrift.
func (t *Tracker) ListChanges() []FileDiff {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	entries := make([]*trackedFile, 0, len(t.order))
	for _, key := range t.order {
		if tf, ok := t.files[key]; ok {
			cp := *tf
			entries = append(entries, &cp)
		}
	}
	var removedDirs map[string]fs.FileMode
	if len(t.removedDirs) > 0 {
		removedDirs = maps.Clone(t.removedDirs)
	}
	t.mu.Unlock()

	cache := newListDriftCache(t.now())
	out := make([]FileDiff, 0, len(entries))
	for _, tf := range entries {
		out = append(out, t.applyLiveDrift(tf, removedDirs, cache))
	}
	return out
}

// GetDiff returns the current-task FileDiff for absPath with live ExternalDrift status.
func (t *Tracker) GetDiff(absPath string) (FileDiff, bool) {
	if t == nil || absPath == "" {
		return FileDiff{}, false
	}
	key := canonicalTrackKey(absPath)
	t.mu.Lock()
	tf, ok := t.files[key]
	if !ok {
		t.mu.Unlock()
		return FileDiff{}, false
	}
	cp := *tf
	var removedDirs map[string]fs.FileMode
	if len(t.removedDirs) > 0 {
		removedDirs = maps.Clone(t.removedDirs)
	}
	t.mu.Unlock()
	return t.applyLiveDrift(&cp, removedDirs, newListDriftCache(t.now())), true
}

// AbsPathByID returns the canonical absolute path for a tracked diff ID.
func (t *Tracker) AbsPathByID(id string) (string, bool) {
	if t == nil || id == "" {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tf := range t.files {
		if tf.id == id {
			return tf.absPath, true
		}
	}
	return "", false
}

// LastWrittenHashByID returns the last written content hash and deletion flag
// for a tracked diff ID without re-reading disk.
func (t *Tracker) LastWrittenHashByID(id string) (hash string, deleted bool, ok bool) {
	if t == nil || id == "" {
		return "", false, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tf := range t.files {
		if tf.id == id {
			return tf.lastWrittenHash, tf.lastWrittenDeleted, true
		}
	}
	return "", false, false
}

// RedactedTextsByID returns bounded, secret-redacted pre-task and current-disk
// full file texts (preserving trailing newlines) for a tracked diff ID.
// Returns complete=false when the diff is missing, binary, exceeded snapshot or
// maxBytes limits, or has experienced external drift.
func (t *Tracker) RedactedTextsByID(id string, maxBytes int) (oldText, newText string, complete bool) {
	if t == nil || id == "" {
		return "", "", false
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}

	t.mu.Lock()
	var tf *trackedFile
	for _, cand := range t.files {
		if cand.id == id {
			cp := *cand
			if cand.baselineRaw != nil {
				cp.baselineRaw = bytes.Clone(cand.baselineRaw)
			}
			tf = &cp
			break
		}
	}
	scrubber := t.scrubber
	t.mu.Unlock()

	if tf == nil || tf.snapshotTooLarge || tf.hadExternalDrift || tf.diff.Binary {
		return "", "", false
	}

	var oldRaw []byte
	if tf.baselineExisted {
		oldRaw = tf.baselineRaw
	}

	var newRaw []byte
	if !tf.lastWrittenDeleted {
		lfi, err := os.Lstat(tf.absPath)
		if err != nil || !lfi.Mode().IsRegular() {
			return "", "", false
		}
		diskRaw, err := os.ReadFile(tf.absPath)
		if err != nil || HashOf(diskRaw) != tf.lastWrittenHash {
			return "", "", false
		}
		newRaw = diskRaw
	} else if _, err := os.Lstat(tf.absPath); !errors.Is(err, os.ErrNotExist) {
		return "", "", false
	}

	if IsBinary(oldRaw) || IsBinary(newRaw) {
		return "", "", false
	}
	if len(oldRaw) > maxBytes || len(newRaw) > maxBytes {
		return "", "", false
	}

	oldStr := string(oldRaw)
	newStr := string(newRaw)
	if scrubber != nil {
		oldStr = scrubber.RedactOverlapping(scrubber.RedactLinesPreservingNewlines(oldStr))
		newStr = scrubber.RedactOverlapping(scrubber.RedactLinesPreservingNewlines(newStr))
	}
	if len(oldStr) > maxBytes || len(newStr) > maxBytes {
		return "", "", false
	}
	return oldStr, newStr, true
}

// HasID reports whether any currently tracked file has the given stable diff ID.
func (t *Tracker) HasID(id string) bool {
	if t == nil || strings.TrimSpace(id) == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, tf := range t.files {
		if tf.id == id {
			return true
		}
	}
	return false
}

// Undo reverts a single file verifiably modified during the current task.
// Before modifying disk, Undo re-validates the live path with os.Lstat and
// PathGuard (refusing swapped symlinks/junctions or out-of-bounds targets) and
// re-hashes the live file, refusing with ErrUndoConflict if the user or an
// external command modified it afterward.
func (t *Tracker) Undo(ctx context.Context, absPath string) (UndoResult, error) {
	return t.UndoExpected(ctx, absPath, "")
}

// UndoExpected reverts a single tracked file like Undo, and when expectedID is
// non-empty atomically verifies under the tracker lock that absPath still refers
// to the tracked record with that exact ID (preventing symlink-swap redirection
// to a different tracked file).
func (t *Tracker) UndoExpected(ctx context.Context, absPath, expectedID string) (UndoResult, error) {
	if t == nil || absPath == "" {
		return UndoResult{}, ErrUndoNotTracked
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return UndoResult{}, err
	}

	key := canonicalTrackKey(absPath)

	t.mu.Lock()
	defer t.mu.Unlock()

	tf, ok := t.files[key]
	if !ok {
		if expectedID != "" {
			for _, other := range t.files {
				if other.id == expectedID {
					return UndoResult{}, fmt.Errorf("%w: %s redirected away from tracked record", ErrUndoConflict, other.displayPath)
				}
			}
		}
		return UndoResult{}, fmt.Errorf("%w: %s", ErrUndoNotTracked, filepath.ToSlash(absPath))
	}
	if expectedID != "" && tf.id != expectedID {
		return UndoResult{}, fmt.Errorf("%w: path resolved to a different tracked file (%s)", ErrUndoConflict, tf.displayPath)
	}
	if tf.snapshotTooLarge {
		return UndoResult{}, fmt.Errorf("%w: %s", ErrUndoSnapshotTooLarge, tf.displayPath)
	}

	op := pathguard.PathOpWrite
	if !tf.baselineExisted {
		op = pathguard.PathOpRemove
	}

	// Enforce symlink/reparse-point rejection and PathGuard re-validation BEFORE
	// reading or mutating disk so a swapped symlink/junction can never escape.
	target, err := t.validateUndoTargetLocked(tf, op)
	if err != nil {
		return UndoResult{}, err
	}

	// Verify disk state matches our last written state and no mid-task external
	// edits occurred between earlier mutations before touching anything.
	if tf.hadExternalDrift || hasExternalDrift(tf) {
		return UndoResult{}, fmt.Errorf("%w: %s", ErrUndoConflict, tf.displayPath)
	}

	safePath := tf.displayPath
	if t.scrubber != nil {
		safePath = t.scrubber.RedactOverlapping(safePath)
	}

	baseName := filepath.Base(tf.absPath)
	if !tf.baselineExisted {
		if err := removeFileAnchored(target.anchorDir, baseName); err != nil {
			return UndoResult{}, fmt.Errorf("filediff: remove created file %q: %w", safePath, err)
		}
		t.removeTrackedLocked(key, tf)
		t.lastReadVer[key] = "missing"
		return UndoResult{
			Path:   safePath,
			Action: "removed_created_file",
		}, nil
	}

	if err := writeFileAnchoredAtomic(ctx, target.anchorDir, target.missingDirs, target.dirPerms, baseName, tf.baselineRaw, tf.baselinePerm); err != nil {
		return UndoResult{}, err
	}
	restoredVer := VersionOf(tf.baselineRaw)
	t.removeTrackedLocked(key, tf)
	t.lastReadVer[key] = restoredVer
	return UndoResult{
		Path:       safePath,
		Action:     "restored",
		NewVersion: restoredVer,
	}, nil
}

// Clear resets all tracked baselines, read versions, and diffs.
func (t *Tracker) Clear() {
	if t == nil {
		return
	}
	t.mu.Lock()
	clear(t.lastReadVer)
	clear(t.pending)
	clear(t.files)
	clear(t.removedDirs)
	t.order = nil
	t.totalSnapBytes = 0
	t.mu.Unlock()
}

func (t *Tracker) ensureTrackedLocked(key, absPath, displayPath string) *trackedFile {
	if tf, ok := t.files[key]; ok {
		if displayPath != "" {
			tf.displayPath = displayPath
		}
		return tf
	}
	t.nextID++
	disp := displayPath
	if disp == "" {
		disp = filepath.ToSlash(absPath)
	}
	tf := &trackedFile{
		id:           fmt.Sprintf("diff_%d", t.nextID),
		absPath:      absPath,
		canonicalDir: evalCanonicalDir(absPath),
		displayPath:  disp,
	}
	t.files[key] = tf
	t.order = append(t.order, key)
	return tf
}

func evalCanonicalDir(absPath string) string {
	dir := filepath.Dir(absPath)
	if dir == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return canonicalTrackKey(resolved)
	}
	return ""
}

func (t *Tracker) removeTrackedLocked(key string, tf *trackedFile) {
	if len(tf.baselineRaw) > 0 {
		t.totalSnapBytes -= len(tf.baselineRaw)
		if t.totalSnapBytes < 0 {
			t.totalSnapBytes = 0
		}
	}
	delete(t.files, key)
	t.order = slices.DeleteFunc(t.order, func(k string) bool { return k == key })
}

func (t *Tracker) now() time.Time {
	if t != nil && t.nowFunc != nil {
		return t.nowFunc()
	}
	return time.Now()
}

func (tf *trackedFile) clearWrittenStat() {
	tf.hasWrittenStat = false
	tf.lastWrittenInfo = nil
	tf.lastWrittenSize = 0
	tf.lastWrittenMode = 0
	tf.lastWrittenMtime = time.Time{}
	tf.lastWrittenAt = time.Time{}
}

type dirEvalKey struct {
	dir          string
	allowMissing bool
}

type dirEvalResult struct {
	liveDir     string
	anchorDir   string
	missingSegs []string
	err         error
}

type dirGuardKey struct {
	cwd string
	dir string
}

type dirGuardResult struct {
	resolvedDir string
	hops        []string
	err         error
}

type listDriftCache struct {
	now       time.Time
	dirEvals  map[dirEvalKey]dirEvalResult
	guardDirs map[dirGuardKey]dirGuardResult
	rootKeys  map[string]struct{}
}

func newListDriftCache(now time.Time) *listDriftCache {
	return &listDriftCache{
		now:       now,
		dirEvals:  make(map[dirEvalKey]dirEvalResult),
		guardDirs: make(map[dirGuardKey]dirGuardResult),
	}
}

func (c *listDriftCache) isWorkspaceRoot(guard *pathguard.PathGuard, absPath string) bool {
	if guard == nil {
		return false
	}
	if c.rootKeys == nil {
		roots := guard.Roots()
		c.rootKeys = make(map[string]struct{}, len(roots))
		for _, r := range roots {
			c.rootKeys[canonicalTrackKey(r)] = struct{}{}
		}
	}
	_, ok := c.rootKeys[canonicalTrackKey(absPath)]
	return ok
}

func (t *Tracker) applyLiveDrift(tf *trackedFile, removedDirs map[string]fs.FileMode, cache *listDriftCache) FileDiff {
	d := tf.diff
	op := pathguard.PathOpWrite
	if !tf.baselineExisted {
		op = pathguard.PathOpRemove
	}
	lfi, lstatErr, err := t.validateLiveDriftTarget(tf, op, removedDirs, cache)
	if err != nil {
		d.ExternalDrift = true
		d.CanUndo = false
		d.UndoBlockedWhy = "undo blocked by path guard or symlink check"
		return d
	}
	if tf.hadExternalDrift {
		d.ExternalDrift = true
		d.CanUndo = false
		d.UndoBlockedWhy = "file modified externally between edits; manual revert required to preserve user changes"
		return d
	}
	if hasExternalDriftFast(tf, lfi, lstatErr, cache.now) {
		d.ExternalDrift = true
		d.CanUndo = false
		d.UndoBlockedWhy = "file modified externally after doro's edit"
	}
	return d
}

type validatedUndoTarget struct {
	anchorDir   string
	missingDirs []string
	dirPerms    []fs.FileMode
}

func evalLiveOrMissingDir(dir string, allowMissing bool) (liveDir, anchorDir string, missingSegs []string, err error) {
	live, err := filepath.EvalSymlinks(dir)
	if err == nil {
		return live, live, nil, nil
	}
	if !allowMissing || !errors.Is(err, os.ErrNotExist) {
		return "", "", nil, err
	}
	cur := filepath.Clean(dir)
	var tail []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", nil, err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		info, stErr := os.Lstat(cur)
		if stErr != nil {
			if errors.Is(stErr, os.ErrNotExist) {
				continue
			}
			return "", "", nil, stErr
		}
		if info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !info.IsDir() {
			return "", "", nil, fmt.Errorf("ancestor %q is not a regular directory", cur)
		}
		evalAnc, evalErr := filepath.EvalSymlinks(cur)
		if evalErr != nil {
			return "", "", nil, evalErr
		}
		for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
			tail[i], tail[j] = tail[j], tail[i]
		}
		parts := make([]string, 0, len(tail)+1)
		parts = append(parts, evalAnc)
		parts = append(parts, tail...)
		return filepath.Join(parts...), evalAnc, tail, nil
	}
}

func (t *Tracker) validateUndoTargetLocked(tf *trackedFile, op pathguard.PathOp) (validatedUndoTarget, error) {
	// Re-resolve the live parent directory under the tracker lock so swapping a
	// parent directory to a symlink/junction during approval can never redirect
	// removal or write onto another directory's file. Missing ancestor
	// directories are permitted ONLY when EVERY missing directory was explicitly
	// removed by this task (RecordRemovedDir), never when a user moved/deleted a
	// parent directory externally after a single-file delete.
	allowMissingParent := tf.lastWrittenDeleted && op == pathguard.PathOpWrite && len(t.removedDirs) > 0
	liveDir, anchorDir, missingSegs, dirErr := evalLiveOrMissingDir(filepath.Dir(tf.absPath), allowMissingParent)
	if dirErr != nil {
		return validatedUndoTarget{}, fmt.Errorf("%w: parent directory for %q is unavailable: %v", ErrUndoConflict, tf.displayPath, dirErr)
	}
	var dirPerms []fs.FileMode
	if len(missingSegs) > 0 {
		dirPerms = make([]fs.FileMode, len(missingSegs))
		curDir := anchorDir
		for i, seg := range missingSegs {
			curDir = filepath.Join(curDir, seg)
			perm, recorded := t.removedDirs[canonicalTrackKey(curDir)]
			if !recorded {
				return validatedUndoTarget{}, fmt.Errorf("%w: missing parent directory %q was not removed by this task", ErrUndoConflict, tf.displayPath)
			}
			if perm.Perm() == 0 {
				perm = 0o700
			}
			dirPerms[i] = perm.Perm()
		}
	}
	liveDirKey := canonicalTrackKey(liveDir)
	if tf.canonicalDir != "" && liveDirKey != tf.canonicalDir {
		return validatedUndoTarget{}, fmt.Errorf("%w: parent directory for %q was redirected", ErrUndoConflict, tf.displayPath)
	}
	liveAbs := filepath.Join(liveDir, filepath.Base(tf.absPath))
	for _, checkPath := range []string{tf.absPath, liveAbs} {
		if lfi, err := os.Lstat(checkPath); err == nil {
			if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return validatedUndoTarget{}, fmt.Errorf("%w: refusing to undo symlink or reparse point %q", ErrUndoConflict, tf.displayPath)
			}
			if lfi.IsDir() {
				return validatedUndoTarget{}, fmt.Errorf("%w: target replaced by directory %q", ErrUndoConflict, tf.displayPath)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return validatedUndoTarget{}, fmt.Errorf("%w: cannot inspect %q: %v", ErrUndoConflict, tf.displayPath, err)
		}
	}

	if t.guard == nil {
		return validatedUndoTarget{anchorDir: anchorDir, missingDirs: missingSegs, dirPerms: dirPerms}, nil
	}
	cwd := t.guard.PrimaryRoot()
	if cwd == "" {
		cwd = filepath.Dir(tf.absPath)
	}
	resolvedAbs, disp, hops, err := t.guard.ResolvePathFrom(cwd, tf.absPath, false)
	if err != nil {
		return validatedUndoTarget{}, fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
	}
	if canonicalTrackKey(resolvedAbs) != canonicalTrackKey(liveAbs) {
		return validatedUndoTarget{}, fmt.Errorf("%w: target %q resolved away from tracked path", ErrUndoConflict, tf.displayPath)
	}
	if tf.canonicalDir != "" && canonicalTrackKey(filepath.Dir(resolvedAbs)) != tf.canonicalDir {
		return validatedUndoTarget{}, fmt.Errorf("%w: parent directory for %q was redirected", ErrUndoConflict, tf.displayPath)
	}
	if err := t.guard.CheckOperationWithHops(op, tf.absPath, resolvedAbs, disp, hops); err != nil {
		return validatedUndoTarget{}, fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
	}
	return validatedUndoTarget{anchorDir: anchorDir, missingDirs: missingSegs, dirPerms: dirPerms}, nil
}

func (t *Tracker) validateLiveDriftTarget(tf *trackedFile, op pathguard.PathOp, removedDirs map[string]fs.FileMode, cache *listDriftCache) (os.FileInfo, error, error) {
	dir := filepath.Dir(tf.absPath)
	allowMissingParent := tf.lastWrittenDeleted && op == pathguard.PathOpWrite && len(removedDirs) > 0

	var evalRes dirEvalResult
	if cache != nil {
		ek := dirEvalKey{dir: dir, allowMissing: allowMissingParent}
		if cached, ok := cache.dirEvals[ek]; ok {
			evalRes = cached
		} else {
			evalRes.liveDir, evalRes.anchorDir, evalRes.missingSegs, evalRes.err = evalLiveOrMissingDir(dir, allowMissingParent)
			cache.dirEvals[ek] = evalRes
		}
	} else {
		evalRes.liveDir, evalRes.anchorDir, evalRes.missingSegs, evalRes.err = evalLiveOrMissingDir(dir, allowMissingParent)
	}
	if evalRes.err != nil {
		return nil, nil, fmt.Errorf("%w: parent directory for %q is unavailable: %v", ErrUndoConflict, tf.displayPath, evalRes.err)
	}
	if len(evalRes.missingSegs) > 0 {
		curDir := evalRes.anchorDir
		for _, seg := range evalRes.missingSegs {
			curDir = filepath.Join(curDir, seg)
			if _, recorded := removedDirs[canonicalTrackKey(curDir)]; !recorded {
				return nil, nil, fmt.Errorf("%w: missing parent directory %q was not removed by this task", ErrUndoConflict, tf.displayPath)
			}
		}
	}
	liveDirKey := canonicalTrackKey(evalRes.liveDir)
	if tf.canonicalDir != "" && liveDirKey != tf.canonicalDir {
		return nil, nil, fmt.Errorf("%w: parent directory for %q was redirected", ErrUndoConflict, tf.displayPath)
	}
	baseName := filepath.Base(tf.absPath)
	liveAbs := filepath.Join(evalRes.liveDir, baseName)

	lfi, lstatErr := os.Lstat(tf.absPath)
	if lstatErr == nil {
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return nil, nil, fmt.Errorf("%w: refusing to undo symlink or reparse point %q", ErrUndoConflict, tf.displayPath)
		}
		if lfi.IsDir() {
			return nil, nil, fmt.Errorf("%w: target replaced by directory %q", ErrUndoConflict, tf.displayPath)
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("%w: cannot inspect %q: %v", ErrUndoConflict, tf.displayPath, lstatErr)
	}

	if liveAbs != tf.absPath {
		if liveLfi, err := os.Lstat(liveAbs); err == nil {
			if liveLfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return nil, nil, fmt.Errorf("%w: refusing to undo symlink or reparse point %q", ErrUndoConflict, tf.displayPath)
			}
			if liveLfi.IsDir() {
				return nil, nil, fmt.Errorf("%w: target replaced by directory %q", ErrUndoConflict, tf.displayPath)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: cannot inspect %q: %v", ErrUndoConflict, tf.displayPath, err)
		}
	}

	if t.guard == nil {
		return lfi, lstatErr, nil
	}
	cwd := t.guard.PrimaryRoot()
	if cwd == "" {
		cwd = dir
	}

	var resolvedAbs, disp string
	var hops []string
	if cache != nil && len(evalRes.missingSegs) == 0 && !strings.ContainsRune(baseName, '\x00') {
		gk := dirGuardKey{cwd: cwd, dir: dir}
		gres, ok := cache.guardDirs[gk]
		if !ok {
			gres.resolvedDir, _, gres.hops, gres.err = t.guard.ResolvePathFrom(cwd, dir, true)
			cache.guardDirs[gk] = gres
		}
		if gres.err != nil {
			return nil, nil, fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, gres.err)
		}
		resolvedAbs = filepath.Join(gres.resolvedDir, baseName)
		if lstatErr != nil && cache.isWorkspaceRoot(t.guard, resolvedAbs) {
			return nil, nil, fmt.Errorf("filediff: undo blocked by PathGuard for %q: workspace root", tf.displayPath)
		}
		disp = t.guard.DisplayPath(resolvedAbs, cwd)
		hops = gres.hops
	} else {
		var err error
		resolvedAbs, disp, hops, err = t.guard.ResolvePathFrom(cwd, tf.absPath, false)
		if err != nil {
			return nil, nil, fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
		}
	}
	if canonicalTrackKey(resolvedAbs) != canonicalTrackKey(liveAbs) {
		return nil, nil, fmt.Errorf("%w: target %q resolved away from tracked path", ErrUndoConflict, tf.displayPath)
	}
	if tf.canonicalDir != "" && canonicalTrackKey(filepath.Dir(resolvedAbs)) != tf.canonicalDir {
		return nil, nil, fmt.Errorf("%w: parent directory for %q was redirected", ErrUndoConflict, tf.displayPath)
	}
	if err := t.guard.CheckOperationWithHops(op, tf.absPath, resolvedAbs, disp, hops); err != nil {
		return nil, nil, fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
	}
	return lfi, lstatErr, nil
}

func statMatchesWithoutRead(tf *trackedFile, lfi os.FileInfo, now time.Time) bool {
	if !tf.hasWrittenStat || tf.lastWrittenInfo == nil || lfi == nil {
		return false
	}
	if tf.lastWrittenAt.IsZero() || tf.lastWrittenMtime.IsZero() {
		return false
	}
	if !lfi.Mode().IsRegular() {
		return false
	}
	if lfi.Size() != tf.lastWrittenSize || lfi.Mode() != tf.lastWrittenMode {
		return false
	}
	if !os.SameFile(tf.lastWrittenInfo, lfi) {
		return false
	}
	mtime := lfi.ModTime()
	if !mtime.Equal(tf.lastWrittenMtime) {
		return false
	}
	if now.Sub(tf.lastWrittenAt) < statGranularityWindow || now.Sub(mtime) < statGranularityWindow {
		return false
	}
	return true
}

func hasExternalDriftFast(tf *trackedFile, lfi os.FileInfo, lstatErr error, now time.Time) bool {
	if lstatErr != nil {
		if errors.Is(lstatErr, os.ErrNotExist) {
			return !tf.lastWrittenDeleted
		}
		return true
	}
	if tf.lastWrittenDeleted {
		return true
	}
	if !lfi.Mode().IsRegular() {
		return true
	}
	if statMatchesWithoutRead(tf, lfi, now) {
		return false
	}
	diskRaw, err := os.ReadFile(tf.absPath)
	if err != nil {
		return true
	}
	return HashOf(diskRaw) != tf.lastWrittenHash
}

func hasExternalDrift(tf *trackedFile) bool {
	lfi, err := os.Lstat(tf.absPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return !tf.lastWrittenDeleted
		}
		// Unreadable disk state conservatively blocks undo.
		return true
	}
	if tf.lastWrittenDeleted {
		return true
	}
	// Reject symlinks, Windows NTFS junctions (ModeIrregular), directories, and
	// special files instead of following them via os.ReadFile.
	if !lfi.Mode().IsRegular() {
		return true
	}
	diskRaw, err := os.ReadFile(tf.absPath)
	if err != nil {
		return true
	}
	return HashOf(diskRaw) != tf.lastWrittenHash
}

// DetectGitState performs a bounded, strictly read-only Git status check for
// absPath (supporting non-Git directories, clean, staged, unstaged, both,
// untracked, and unknown on git error/timeout).
func DetectGitState(ctx context.Context, absPath string) GitState {
	return DetectGitStateWithGuard(ctx, absPath, nil)
}

// DetectGitState performs a bounded, strictly read-only Git status check for
// absPath using the tracker's PathGuard, secret scrubber, and extra secret names.
func (t *Tracker) DetectGitState(ctx context.Context, absPath string) GitState {
	if t == nil {
		return DetectGitStateWithGuard(ctx, absPath, nil)
	}
	return DetectGitStateWithSecrets(ctx, absPath, t.guard, t.scrubber, t.extraSecretNames)
}

// DetectGitStateWithGuard performs a bounded, strictly read-only Git status
// check for absPath while respecting confined PathGuard workspace boundaries
// so parent Git repos outside the workspace are never inspected.
func DetectGitStateWithGuard(ctx context.Context, absPath string, guard *pathguard.PathGuard) GitState {
	return DetectGitStateWithSecrets(ctx, absPath, guard, nil, nil)
}

// DetectGitStateWithSecrets performs a bounded, strictly read-only Git status
// check for absPath while respecting confined PathGuard workspace boundaries
// and stripping both scrubber-registered secret values and custom secret env
// variable names (e.g. --secret-env USER) from the spawned git environment.
func DetectGitStateWithSecrets(ctx context.Context, absPath string, guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber, extraSecretNames []string) GitState {
	return detectGitStateWithEnv(ctx, absPath, guard, gitSafeEnv(os.Environ(), scrubber, extraSecretNames))
}

func detectGitStateWithEnv(ctx context.Context, absPath string, guard *pathguard.PathGuard, env []string) GitState {
	repoRoot := findGitRoot(absPath, guard)
	if repoRoot == "" {
		return GitStateNonGit
	}
	rel, err := filepath.Rel(repoRoot, absPath)
	if err != nil || rel == "" || strings.HasPrefix(rel, "..") {
		return GitStateNonGit
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, gitStatusTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "git", "-C", repoRoot, "status", "--porcelain=v1", "-z", "--", filepath.ToSlash(rel))
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return GitStateUnknown
	}
	return parsePorcelainGitState(out)
}

var gitAllowedEnvKeys = map[string]struct{}{
	"PATH":                             {},
	"SYSTEMROOT":                       {},
	"WINDIR":                           {},
	"COMSPEC":                          {},
	"PATHEXT":                          {},
	"TEMP":                             {},
	"TMP":                              {},
	"TMPDIR":                           {},
	"HOME":                             {},
	"USERPROFILE":                      {},
	"HOMEDRIVE":                        {},
	"HOMEPATH":                         {},
	"APPDATA":                          {},
	"LOCALAPPDATA":                     {},
	"XDG_CONFIG_HOME":                  {},
	"USER":                             {},
	"USERNAME":                         {},
	"LOGNAME":                          {},
	"LANG":                             {},
	"LC_ALL":                           {},
	"LC_CTYPE":                         {},
	"TZ":                               {},
	"GIT_CONFIG_GLOBAL":                {},
	"GIT_CONFIG_NOSYSTEM":              {},
	"GIT_CONFIG_SYSTEM":                {},
	"GIT_DIR":                          {},
	"GIT_WORK_TREE":                    {},
	"GIT_INDEX_FILE":                   {},
	"GIT_OBJECT_DIRECTORY":             {},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {},
	"GIT_CEILING_DIRECTORIES":          {},
	"GIT_DISCOVERY_ACROSS_FILESYSTEM":  {},
}

// gitSafeEnv constructs a minimal, allowlisted environment for read-only git
// baseline detection, stripping all model provider API keys, developer secrets,
// and custom --secret-env variables before spawning git.
func gitSafeEnv(base []string, scrubber *secrets.SecretScrubber, extraSecretNames []string) []string {
	cleaned := secrets.CleanSubprocessEnv(base, scrubber, extraSecretNames)
	out := make([]string, 0, len(cleaned)+2)
	for _, entry := range cleaned {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(strings.TrimSpace(k))
		if _, allowed := gitAllowedEnvKeys[upper]; allowed {
			out = append(out, entry)
		}
	}
	return append(out, "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
}

func parsePorcelainGitState(out []byte) GitState {
	if len(out) < 2 {
		return GitStateClean
	}
	x, y := out[0], out[1]
	if x == '?' && y == '?' {
		return GitStateUntracked
	}
	staged := x != ' ' && x != '?' && x != '!'
	unstaged := y != ' ' && y != '?' && y != '!'
	switch {
	case staged && unstaged:
		return GitStateBoth
	case staged:
		return GitStateStaged
	case unstaged:
		return GitStateUnstaged
	default:
		return GitStateClean
	}
}

func findGitRoot(absPath string, guard *pathguard.PathGuard) string {
	dir := filepath.Clean(absPath)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		dir = filepath.Dir(dir)
	}
	var stopRoot string
	if guard != nil && guard.Confined() {
		if root, ok := guard.MatchRoot(dir); ok {
			stopRoot = filepath.Clean(root)
		} else {
			return ""
		}
	}
	for dir != "" {
		if info, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && (info.IsDir() || info.Mode().IsRegular()) {
			return dir
		}
		if stopRoot != "" && canonicalTrackKey(dir) == canonicalTrackKey(stopRoot) {
			break
		}
		parent := filepath.Dir(dir)
		if parent == "" || parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func canonicalTrackKey(absPath string) string {
	c := filepath.ToSlash(filepath.Clean(absPath))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(c)
	}
	return c
}
