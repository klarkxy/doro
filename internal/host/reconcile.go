package host

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/klarkxy/doro/internal/pathguard"
	"github.com/klarkxy/doro/internal/secrets"
)

const (
	// maxReconcileHashBytes bounds on-disk SHA-256 hashing during archive resume
	// so huge externally replaced files cannot stall host wake-up (64 MiB).
	maxReconcileHashBytes = 64 << 20
)

var (
	errReconcileTOCTOU   = errors.New("host: file identity changed during reconciliation")
	errReconcileTooLarge = errors.New("host: file exceeded reconciliation hash size limit")
)

// FileReconcileStatus classifies a previously touched file's live on-disk state
// relative to the digest recorded when the session was archived (#416/#10).
type FileReconcileStatus string

const (
	// FileUnchanged means the live file matches the last hash written by doro
	// (or remains absent when the last recorded action was a deletion).
	FileUnchanged FileReconcileStatus = "unchanged"
	// FileExternallyModified means the file on disk diverged after archive
	// (different content hash, replaced by non-regular entry, oversized, or recreated after deletion).
	FileExternallyModified FileReconcileStatus = "externally_modified"
	// FileMissing means a created/modified file no longer exists on disk.
	FileMissing FileReconcileStatus = "missing"
	// FileOutOfBounds means the recorded path is blocked by PathGuard, escapes
	// workspace confinement, or traverses a symlink/NTFS reparse point.
	FileOutOfBounds FileReconcileStatus = "out_of_bounds"
)

// FileReconcileEntry describes the disk reconciliation outcome for one file.
type FileReconcileEntry struct {
	Path         string              `json:"path"`
	ChangeType   string              `json:"change_type,omitempty"`
	Status       FileReconcileStatus `json:"status"`
	ExpectedHash string              `json:"expected_hash,omitempty"`
	CurrentHash  string              `json:"current_hash,omitempty"`
	Detail       string              `json:"detail,omitempty"`
}

// ReconcileReport summarizes on-disk and runtime-state reconciliation performed
// when resuming an archived logical session (#416/#10). Resume NEVER replays
// previous writes or commands automatically.
type ReconcileReport struct {
	Files               []FileReconcileEntry `json:"files,omitempty"`
	Unchanged           []string             `json:"unchanged,omitempty"`
	ExternallyModified  []string             `json:"externally_modified,omitempty"`
	Missing             []string             `json:"missing,omitempty"`
	OutOfBounds         []string             `json:"out_of_bounds,omitempty"`
	StoppedBGProcs      int                  `json:"stopped_bg_procs,omitempty"`
	UnrecoveredBindings []string             `json:"unrecovered_bindings,omitempty"`
	HadUnknownReceipts  bool                 `json:"had_unknown_receipts,omitempty"`
}

// Clone returns a deep copy of r (nil-safe).
func (r *ReconcileReport) Clone() *ReconcileReport {
	if r == nil {
		return nil
	}
	cp := *r
	cp.Files = slices.Clone(r.Files)
	cp.Unchanged = slices.Clone(r.Unchanged)
	cp.ExternallyModified = slices.Clone(r.ExternallyModified)
	cp.Missing = slices.Clone(r.Missing)
	cp.OutOfBounds = slices.Clone(r.OutOfBounds)
	cp.UnrecoveredBindings = slices.Clone(r.UnrecoveredBindings)
	return &cp
}

// IsEmpty reports whether the archive carried no reconciliation facts at all.
func (r ReconcileReport) IsEmpty() bool {
	return len(r.Files) == 0 && !r.HasIssues()
}

// HasIssues reports whether reconciliation detected external disk drift,
// missing/out-of-bounds files, terminated background processes, unrecovered
// bindings, or prior unknown-outcome host writes.
func (r ReconcileReport) HasIssues() bool {
	return len(r.ExternallyModified) > 0 ||
		len(r.Missing) > 0 ||
		len(r.OutOfBounds) > 0 ||
		r.StoppedBGProcs > 0 ||
		len(r.UnrecoveredBindings) > 0 ||
		r.HadUnknownReceipts
}

// Notice formats a concise, bounded, human/model-readable summary of the
// reconciliation outcome suitable for WakeTwoBeat notices and UI reopen banners.
func (r ReconcileReport) Notice() string {
	if r.IsEmpty() {
		return ""
	}
	var parts []string
	if len(r.ExternallyModified) > 0 {
		parts = append(parts, fmt.Sprintf("Disk reconciliation: externally modified since archive: %s.", formatBoundedList(r.ExternallyModified)))
	}
	if len(r.Missing) > 0 {
		parts = append(parts, fmt.Sprintf("Missing on disk since archive: %s.", formatBoundedList(r.Missing)))
	}
	if len(r.OutOfBounds) > 0 {
		parts = append(parts, fmt.Sprintf("Skipped out-of-bounds/symlink paths during reconciliation: %s.", formatBoundedList(r.OutOfBounds)))
	}
	if len(r.Unchanged) > 0 && len(r.ExternallyModified) == 0 && len(r.Missing) == 0 && len(r.OutOfBounds) == 0 {
		parts = append(parts, fmt.Sprintf("Disk reconciliation: %d previously touched file(s) unchanged on disk.", len(r.Unchanged)))
	}
	if r.StoppedBGProcs > 0 {
		parts = append(parts, fmt.Sprintf("%d background process(es) were terminated at archive time and were NOT automatically restarted.", r.StoppedBGProcs))
	}
	if len(r.UnrecoveredBindings) > 0 {
		parts = append(parts, fmt.Sprintf("Unrecovered non-serializable bindings: %s.", formatBoundedList(r.UnrecoveredBindings)))
	}
	if r.HadUnknownReceipts {
		parts = append(parts, "The prior session ended with unknown-outcome host writes; inspect current on-disk state before retrying mutating actions.")
	}
	if r.HasIssues() {
		parts = append(parts, "No previous writes or commands were automatically replayed.")
	}
	return strings.Join(parts, " ")
}

// ReconcileArchive inspects persisted session metadata against the live
// filesystem under guard (rejecting direct and intermediate symlinks, NTFS
// reparse points, and PathGuard escapes) without mutating disk or replaying
// any side effect.
func ReconcileArchive(persisted *PersistedSession, guard *pathguard.PathGuard) ReconcileReport {
	return ReconcileArchiveWithRedactor(persisted, guard, nil)
}

// ReconcileArchiveWithRedactor performs ReconcileArchive while scrubbing secret
// literals from reported paths and binding names using scrubber.
func ReconcileArchiveWithRedactor(persisted *PersistedSession, guard *pathguard.PathGuard, scrubber *secrets.SecretScrubber) ReconcileReport {
	if persisted == nil {
		return ReconcileReport{}
	}

	redact := func(s string) string {
		if scrubber == nil || s == "" {
			return s
		}
		return scrubber.RedactOverlapping(s)
	}

	report := ReconcileReport{
		StoppedBGProcs:     max(0, persisted.HadRunningBGProcs),
		HadUnknownReceipts: persisted.HadUnknownReceipts,
	}

	// Collect unrecovered (non-restorable) VM bindings from the archive manifest.
	for _, b := range persisted.Archive.Bindings {
		if b.Restorable {
			continue
		}
		label := redact(strings.TrimSpace(b.Name))
		if label == "" {
			continue
		}
		if reason := redact(strings.TrimSpace(b.DroppedReason)); reason != "" {
			label = fmt.Sprintf("%s (%s)", label, reason)
		}
		report.UnrecoveredBindings = append(report.UnrecoveredBindings, label)
	}

	if len(persisted.TouchedFiles) == 0 {
		return report
	}

	dedup := dedupPersistedFiles(persisted.TouchedFiles)

	// Prefer guard.PrimaryRoot() for workspace-root-relative display paths (as
	// recorded by filediff.Tracker even after cd("sub")), falling back to
	// persisted.CWD when absent or when guard == nil.
	rawCWD := strings.TrimSpace(persisted.CWD)
	primaryBase := rawCWD
	fallbackBase := ""
	if guard != nil && strings.TrimSpace(guard.PrimaryRoot()) != "" {
		primaryBase = guard.PrimaryRoot()
		if rawCWD != "" && !sameCleanPath(rawCWD, primaryBase) {
			if absCWD, _, cwdHops, err := guard.ResolvePathFrom(primaryBase, rawCWD, true); err == nil &&
				!hasDisallowedHop(cwdHops, primaryBase, rawCWD) &&
				!sameCleanPath(absCWD, primaryBase) {
				fallbackBase = absCWD
			}
		}
	}

	for _, tf := range dedup {
		baseDir := primaryBase
		if tf.HasRootIndex && guard != nil {
			roots := guard.Roots()
			if tf.RootIndex >= 0 && tf.RootIndex < len(roots) {
				baseDir = roots[tf.RootIndex]
			}
		} else if !filepath.IsAbs(tf.Path) && fallbackBase != "" {
			// Legacy archives without RootIndex: if tf.Path is a safe downward
			// relative path absent under PrimaryRoot, fall back to persisted.CWD.
			cleanRel := filepath.ToSlash(filepath.Clean(tf.Path))
			if cleanRel != ".." && !strings.HasPrefix(cleanRel, "../") {
				if _, err := os.Lstat(filepath.Join(primaryBase, tf.Path)); errors.Is(err, os.ErrNotExist) {
					if _, cwdErr := os.Lstat(filepath.Join(fallbackBase, tf.Path)); cwdErr == nil {
						baseDir = fallbackBase
					}
				}
			}
		}
		entry := reconcileOneFile(tf, baseDir, rawCWD, guard, redact)
		report.Files = append(report.Files, entry)
		switch entry.Status {
		case FileUnchanged:
			report.Unchanged = append(report.Unchanged, entry.Path)
		case FileExternallyModified:
			report.ExternallyModified = append(report.ExternallyModified, entry.Path)
		case FileMissing:
			report.Missing = append(report.Missing, entry.Path)
		case FileOutOfBounds:
			report.OutOfBounds = append(report.OutOfBounds, entry.Path)
		}
	}

	return report
}

func reconcileOneFile(tf PersistedFileState, baseDir, rawCWD string, guard *pathguard.PathGuard, redact func(string) string) FileReconcileEntry {
	confined := guard != nil && guard.Confined()
	safePath := func(disp string) string {
		if strings.TrimSpace(tf.DisplayPath) != "" {
			return redact(tf.DisplayPath)
		}
		if disp != "" {
			return redact(disp)
		}
		if confined && filepath.IsAbs(tf.Path) {
			// Never expose raw out-of-workspace absolute host paths to JS or
			// notices under confined mode (matches PathGuard.DisplayPath).
			return redact(filepath.Base(tf.Path))
		}
		return redact(filepath.ToSlash(tf.Path))
	}

	entry := FileReconcileEntry{
		Path:         safePath(""),
		ChangeType:   tf.ChangeType,
		ExpectedHash: tf.LastWrittenHash,
	}

	rawCandidate := tf.Path
	if !filepath.IsAbs(rawCandidate) && strings.TrimSpace(baseDir) != "" {
		rawCandidate = filepath.Join(baseDir, rawCandidate)
	}

	targetAbs := rawCandidate
	if guard != nil {
		absPath, dispPath, hops, err := guard.ResolvePathFrom(baseDir, tf.Path, false)
		if err != nil {
			entry.Path = safePath(dispPath)
			entry.Status = FileOutOfBounds
			entry.Detail = "blocked by workspace confinement or path guardrail"
			return entry
		}
		entry.Path = safePath(dispPath)
		if hasDisallowedHop(hops, baseDir, rawCWD) {
			entry.Status = FileOutOfBounds
			entry.Detail = "symlink or reparse point rejected during archive reconciliation"
			return entry
		}
		if err := guard.CheckOperationWithHops(pathguard.PathOpRead, tf.Path, absPath, dispPath, hops); err != nil {
			entry.Status = FileOutOfBounds
			entry.Detail = "blocked by path guardrail sensitive-path rule"
			return entry
		}
		targetAbs = absPath
	} else if hasSymlinkBelowBase(baseDir, targetAbs) {
		entry.Status = FileOutOfBounds
		entry.Detail = "symlink or reparse point rejected during archive reconciliation"
		return entry
	}

	lfi, err := os.Lstat(targetAbs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if tf.ChangeType == "deleted" && tf.LastWrittenHash == "" {
				entry.Status = FileUnchanged
				return entry
			}
			entry.Status = FileMissing
			return entry
		}
		entry.Status = FileOutOfBounds
		entry.Detail = "file could not be inspected"
		return entry
	}
	if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		entry.Status = FileOutOfBounds
		entry.Detail = "symlink or reparse point rejected during archive reconciliation"
		return entry
	}
	if !lfi.Mode().IsRegular() {
		entry.Status = FileExternallyModified
		entry.Detail = "path is no longer a regular file"
		return entry
	}

	// If the recorded mutation deleted the file, a regular file now existing at
	// that path means the file was externally recreated.
	if tf.ChangeType == "deleted" && tf.LastWrittenHash == "" {
		entry.Status = FileExternallyModified
		entry.Detail = "file was recreated externally after deletion"
		return entry
	}

	curHash, hashErr := sha256FileBounded(targetAbs, lfi, maxReconcileHashBytes)
	if hashErr != nil {
		if errors.Is(hashErr, errReconcileTooLarge) {
			entry.Status = FileExternallyModified
			entry.Detail = "file exceeded 64 MiB reconciliation hash limit"
			return entry
		}
		entry.Status = FileOutOfBounds
		if errors.Is(hashErr, errReconcileTOCTOU) {
			entry.Detail = "file identity changed during reconciliation"
		} else {
			entry.Detail = "file could not be hashed"
		}
		return entry
	}
	entry.CurrentHash = curHash

	if tf.LastWrittenHash != "" && strings.EqualFold(curHash, tf.LastWrittenHash) {
		entry.Status = FileUnchanged
		return entry
	}
	entry.Status = FileExternallyModified
	return entry
}

// hasDisallowedHop reports whether any symlink hop traversed by PathGuard lies
// outside strict OS-level ancestors of canonBase (e.g. permitting macOS
// /var -> /private/var above the workspace root while rejecting every direct or
// intermediate symlink inside/below the workspace or outside target path).
func hasDisallowedHop(hops []string, canonBase, rawBase string) bool {
	for _, hop := range hops {
		if isStrictAncestorPath(hop, canonBase) {
			continue
		}
		if rawBase != "" && isStrictAncestorPath(hop, rawBase) {
			evalHop, err1 := filepath.EvalSymlinks(hop)
			evalParent, err2 := filepath.EvalSymlinks(filepath.Dir(hop))
			if err1 == nil && err2 == nil &&
				isStrictAncestorPath(evalHop, canonBase) &&
				isStrictAncestorPath(evalParent, canonBase) {
				continue
			}
		}
		return true
	}
	return false
}

// hasSymlinkBelowBase walks components from baseDir down to targetAbs (or from
// filesystem root if targetAbs is not under baseDir) via os.Lstat, returning
// true if any component is a symlink or Windows NTFS reparse point.
func hasSymlinkBelowBase(baseDir, targetAbs string) bool {
	cleanTarget := filepath.Clean(targetAbs)
	cleanBase := filepath.Clean(baseDir)

	var walkRoot, rel string
	if strings.TrimSpace(baseDir) != "" {
		if r, err := filepath.Rel(cleanBase, cleanTarget); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) && !filepath.IsAbs(r) {
			walkRoot = cleanBase
			rel = r
		}
	}
	if walkRoot == "" {
		vol := filepath.VolumeName(cleanTarget)
		rest := cleanTarget[len(vol):]
		walkRoot = vol
		if strings.HasPrefix(rest, string(filepath.Separator)) || strings.HasPrefix(rest, "/") {
			walkRoot += string(filepath.Separator)
			rest = strings.TrimLeft(rest, `/\`)
		}
		rel = rest
	}
	if rel == "" || rel == "." {
		return false
	}

	cur := walkRoot
	for _, part := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		lfi, err := os.Lstat(cur)
		if err != nil {
			// Missing leaf is handled as FileMissing downstream.
			return false
		}
		if lfi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return true
		}
	}
	return false
}

func isStrictAncestorPath(ancestor, descendant string) bool {
	if strings.TrimSpace(ancestor) == "" || strings.TrimSpace(descendant) == "" {
		return false
	}
	a := filepath.Clean(ancestor)
	d := filepath.Clean(descendant)
	if sameCleanPath(a, d) {
		return false
	}
	rel, err := filepath.Rel(a, d)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func sameCleanPath(a, b string) bool {
	ca := filepath.ToSlash(filepath.Clean(a))
	cb := filepath.ToSlash(filepath.Clean(b))
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func sha256FileBounded(path string, expectedLFI os.FileInfo, maxBytes int64) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || (expectedLFI != nil && !os.SameFile(expectedLFI, fi)) {
		return "", errReconcileTOCTOU
	}
	if maxBytes > 0 && fi.Size() > maxBytes {
		return "", errReconcileTooLarge
	}

	h := sha256.New()
	var r io.Reader = f
	if maxBytes > 0 {
		r = io.LimitReader(f, maxBytes+1)
	}
	n, err := io.Copy(h, r)
	if err != nil {
		return "", err
	}
	if maxBytes > 0 && n > maxBytes {
		return "", errReconcileTooLarge
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
