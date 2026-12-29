package filediff

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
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

	gitStatusTimeout = 2 * time.Second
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

// TrackerOptions configures optional size bounds on a Tracker.
type TrackerOptions struct {
	MaxSnapshotBytes      int
	MaxTotalSnapshotBytes int
	MaxDiffLines          int
	MaxDiffBytes          int
}

type trackedFile struct {
	id                 string
	absPath            string
	displayPath        string
	preTaskGit         GitState
	baselineCaptured   bool
	baselineExisted    bool
	baselinePerm       fs.FileMode
	baselineRaw        []byte
	baselineVersion    string
	snapshotTooLarge   bool
	lastChangeType     string
	lastWrittenHash    string
	lastWrittenDeleted bool
	lastVersion        string
	diff               FileDiff
}

// Tracker tracks read versions, pre-task baselines (preserving pre-existing
// staged/unstaged/untracked user edits and non-Git directories), current-task
// bounded unified diffs, external drift, and conflict-checked undo per session.
type Tracker struct {
	mu           sync.Mutex
	guard        *pathguard.PathGuard
	scrubber     *secrets.SecretScrubber
	maxSnapBytes int
	maxTotalSnap int
	maxDiffLines int
	maxDiffBytes int

	nextID         int
	totalSnapBytes int
	lastReadVer    map[string]string
	files          map[string]*trackedFile
	order          []string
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
		guard:        guard,
		scrubber:     scrubber,
		maxSnapBytes: maxSnap,
		maxTotalSnap: maxTotal,
		maxDiffLines: maxLines,
		maxDiffBytes: maxBytes,
		lastReadVer:  make(map[string]string),
		files:        make(map[string]*trackedFile),
	}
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

// CheckPrecondition validates optimistic concurrency before modifying absPath.
// If expectedVersion is supplied, actual disk version must match it.
// Even when expectedVersion is empty, if this session previously read or wrote
// absPath, disk contents must still match that last known version.
func (t *Tracker) CheckPrecondition(absPath, expectedVersion string, currentRaw []byte, exists bool) error {
	actual := "missing"
	if exists {
		actual = VersionOf(currentRaw)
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

// CaptureBaselineOnce captures the pre-task state of absPath the FIRST time
// this task mutates it, keeping pre-existing user changes intact for diffing
// and conflict-checked undo. Subsequent calls for the same path are no-ops.
func (t *Tracker) CaptureBaselineOnce(absPath, displayPath string, raw []byte, perm fs.FileMode, existed bool, gitState GitState) {
	if t == nil || absPath == "" {
		return
	}
	key := canonicalTrackKey(absPath)

	t.mu.Lock()
	defer t.mu.Unlock()

	tf := t.ensureTrackedLocked(key, absPath, displayPath)
	if tf.baselineCaptured {
		return
	}
	tf.baselineCaptured = true
	tf.baselineExisted = existed
	tf.baselinePerm = perm.Perm()
	if tf.baselinePerm == 0 {
		tf.baselinePerm = 0o644
	}
	tf.preTaskGit = gitState
	if existed {
		tf.baselineVersion = VersionOf(raw)
		if len(raw) <= t.maxSnapBytes && t.totalSnapBytes+len(raw) <= t.maxTotalSnap {
			tf.baselineRaw = bytes.Clone(raw)
			t.totalSnapBytes += len(raw)
		} else {
			tf.snapshotTooLarge = true
		}
	} else {
		tf.baselineVersion = "missing"
	}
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

	tf := t.ensureTrackedLocked(key, absPath, displayPath)
	if !tf.baselineCaptured {
		// Defensive fallback if caller skipped CaptureBaselineOnce.
		tf.baselineCaptured = true
		tf.baselineExisted = len(oldRaw) > 0 || changeType != "created"
		tf.baselinePerm = 0o644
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

	// Determine net change type relative to pre-task baseline.
	netChange := changeType
	if changeType == "deleted" {
		tf.lastWrittenDeleted = true
		tf.lastWrittenHash = ""
		tf.lastVersion = "missing"
		t.lastReadVer[key] = "missing"
	} else {
		tf.lastWrittenDeleted = false
		tf.lastWrittenHash = HashOf(newRaw)
		if newVersion == "" {
			newVersion = VersionOf(newRaw)
		}
		tf.lastVersion = newVersion
		t.lastReadVer[key] = newVersion
		if !tf.baselineExisted {
			netChange = "created"
		} else {
			netChange = "modified"
		}
	}
	tf.lastChangeType = netChange

	baseBytes := oldRaw
	if !tf.snapshotTooLarge {
		if tf.baselineExisted {
			baseBytes = tf.baselineRaw
		} else {
			baseBytes = nil
		}
	}
	diffRes := ComputeUnifiedDiff(tf.displayPath, baseBytes, newRaw, DiffOptions{
		MaxLines: t.maxDiffLines,
		MaxBytes: t.maxDiffBytes,
		Redactor: t.scrubber,
	})

	safePath := tf.displayPath
	if t.scrubber != nil {
		safePath = t.scrubber.RedactOverlapping(safePath)
	}

	canUndo := !tf.snapshotTooLarge
	blockedWhy := ""
	if tf.snapshotTooLarge {
		blockedWhy = "pre-edit snapshot exceeded size cap"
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
	}
	return tf.diff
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
	t.mu.Unlock()

	out := make([]FileDiff, 0, len(entries))
	for _, tf := range entries {
		out = append(out, t.applyLiveDrift(tf))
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
	t.mu.Unlock()
	return t.applyLiveDrift(&cp), true
}

// Undo reverts a single file verifiably modified during the current task.
// Before modifying disk, Undo re-validates the live path with os.Lstat and
// PathGuard (refusing swapped symlinks/junctions or out-of-bounds targets) and
// re-hashes the live file, refusing with ErrUndoConflict if the user or an
// external command modified it afterward.
func (t *Tracker) Undo(ctx context.Context, absPath string) (UndoResult, error) {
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
		return UndoResult{}, fmt.Errorf("%w: %s", ErrUndoNotTracked, filepath.ToSlash(absPath))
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
	if err := t.validateUndoTargetLocked(tf, op); err != nil {
		return UndoResult{}, err
	}

	// Verify disk state matches our last written state before touching anything.
	if hasExternalDrift(tf) {
		return UndoResult{}, fmt.Errorf("%w: %s", ErrUndoConflict, tf.displayPath)
	}

	safePath := tf.displayPath
	if t.scrubber != nil {
		safePath = t.scrubber.RedactOverlapping(safePath)
	}

	if !tf.baselineExisted {
		if err := os.Remove(tf.absPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return UndoResult{}, fmt.Errorf("filediff: remove created file %q: %w", safePath, err)
		}
		t.removeTrackedLocked(key, tf)
		t.lastReadVer[key] = "missing"
		return UndoResult{
			Path:   safePath,
			Action: "removed_created_file",
		}, nil
	}

	if err := WriteFileAtomic(ctx, tf.absPath, tf.baselineRaw, tf.baselinePerm); err != nil {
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
	clear(t.files)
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
		id:          fmt.Sprintf("diff_%d", t.nextID),
		absPath:     absPath,
		displayPath: disp,
	}
	t.files[key] = tf
	t.order = append(t.order, key)
	return tf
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

func (t *Tracker) applyLiveDrift(tf *trackedFile) FileDiff {
	d := tf.diff
	op := pathguard.PathOpWrite
	if !tf.baselineExisted {
		op = pathguard.PathOpRemove
	}
	if err := t.validateUndoTargetLocked(tf, op); err != nil {
		d.ExternalDrift = true
		d.CanUndo = false
		d.UndoBlockedWhy = "undo blocked by path guard or symlink check"
		return d
	}
	if hasExternalDrift(tf) {
		d.ExternalDrift = true
		d.CanUndo = false
		d.UndoBlockedWhy = "file modified externally after doro's edit"
	}
	return d
}

func (t *Tracker) validateUndoTargetLocked(tf *trackedFile, op pathguard.PathOp) error {
	if lfi, err := os.Lstat(tf.absPath); err == nil {
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("%w: refusing to undo symlink or reparse point %q", ErrUndoConflict, tf.displayPath)
		}
		if lfi.IsDir() {
			return fmt.Errorf("%w: target replaced by directory %q", ErrUndoConflict, tf.displayPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: cannot inspect %q: %v", ErrUndoConflict, tf.displayPath, err)
	}

	if t.guard == nil {
		return nil
	}
	cwd := t.guard.PrimaryRoot()
	if cwd == "" {
		cwd = filepath.Dir(tf.absPath)
	}
	resolvedAbs, disp, hops, err := t.guard.ResolvePathFrom(cwd, tf.absPath, false)
	if err != nil {
		return fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
	}
	if err := t.guard.CheckOperationWithHops(op, tf.absPath, resolvedAbs, disp, hops); err != nil {
		return fmt.Errorf("filediff: undo blocked by PathGuard for %q: %w", tf.displayPath, err)
	}
	return nil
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

// DetectGitStateWithGuard performs a bounded, strictly read-only Git status
// check for absPath while respecting confined PathGuard workspace boundaries
// so parent Git repos outside the workspace are never inspected.
func DetectGitStateWithGuard(ctx context.Context, absPath string, guard *pathguard.PathGuard) GitState {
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
	cmd.Env = append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		return GitStateUnknown
	}
	return parsePorcelainGitState(out)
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
