package approval

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// WriteConflictError is a structured error returned when two writers (such as
// parent + subagent or two concurrent subagents) collide on the same canonical
// file path or attempt to write against a stale file version (#457).
type WriteConflictError struct {
	Path             string `json:"path"`
	RequestingOwner  string `json:"requesting_owner"`
	ConflictingOwner string `json:"conflicting_owner,omitempty"`
	ExpectedVersion  string `json:"expected_version,omitempty"`
	CurrentVersion   string `json:"current_version,omitempty"`
	Reason           string `json:"reason"`
}

func (e *WriteConflictError) Error() string {
	if e == nil {
		return ErrWriteConflict.Error()
	}
	var parts []string
	if e.Path != "" {
		parts = append(parts, fmt.Sprintf("path=%q", e.Path))
	}
	if e.RequestingOwner != "" {
		parts = append(parts, fmt.Sprintf("writer=%s", e.RequestingOwner))
	}
	if e.ConflictingOwner != "" {
		parts = append(parts, fmt.Sprintf("conflict_with=%s", e.ConflictingOwner))
	}
	if e.ExpectedVersion != "" || e.CurrentVersion != "" {
		parts = append(parts, fmt.Sprintf("expected=%s current=%s", e.ExpectedVersion, e.CurrentVersion))
	}
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	if len(parts) == 0 {
		return ErrWriteConflict.Error()
	}
	return fmt.Sprintf("%s: %s", ErrWriteConflict.Error(), strings.Join(parts, "; "))
}

func (e *WriteConflictError) Unwrap() error {
	return ErrWriteConflict
}

// WriteMutationRecord records a committed write performed through WriteGuard
// so host cancellation and human takeover can report external side effects
// across parent and subagent writers cleanly.
type WriteMutationRecord struct {
	Seq         uint64    `json:"seq"`
	Owner       string    `json:"owner"`
	Path        string    `json:"path"`
	DisplayPath string    `json:"display_path,omitempty"`
	Version     string    `json:"version,omitempty"`
	ChangeType  string    `json:"change_type,omitempty"`
	Timestamp   time.Time `json:"timestamp"`
}

type activeWriteEntry struct {
	owner     string
	token     uint64
	startedAt time.Time
}

type committedVersionEntry struct {
	version string
	owner   string
	seq     uint64
}

// WriteGuard coordinates file writes across a parent Window and all concurrent
// subagents in the same host so same-file write collisions and cross-actor
// stale-version clobbers are detected and rejected cleanly (#457).
type WriteGuard struct {
	mu           sync.Mutex
	nextToken    uint64
	nextSeq      uint64
	active       map[string]activeWriteEntry
	committed    map[string]committedVersionEntry
	ownerReads   map[string]map[string]string // owner -> canonicalKey -> version
	mutations    []WriteMutationRecord
	maxMutations int
}

// NewWriteGuard creates a host-level file write conflict coordinator.
func NewWriteGuard() *WriteGuard {
	return &WriteGuard{
		active:       make(map[string]activeWriteEntry),
		committed:    make(map[string]committedVersionEntry),
		ownerReads:   make(map[string]map[string]string),
		maxMutations: 256,
	}
}

// CanonicalWriteKey normalizes an absolute path into a deterministic key for
// conflict detection (case-folded on Windows/macOS matching fsbackend/filediff).
func CanonicalWriteKey(absPath string) string {
	clean := filepath.Clean(strings.TrimSpace(absPath))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil && resolved != "" {
		clean = filepath.Clean(resolved)
	} else if parent := filepath.Dir(clean); parent != "" && parent != clean {
		if resolvedParent, pErr := filepath.EvalSymlinks(parent); pErr == nil && resolvedParent != "" {
			clean = filepath.Join(resolvedParent, filepath.Base(clean))
		}
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(clean)
	}
	return clean
}

// WriteLease represents an active exclusive write claim held by one owner on a
// canonical path. Call Commit on successful disk mutation and always defer Release.
type WriteLease struct {
	guard       *WriteGuard
	key         string
	owner       string
	displayPath string
	token       uint64
	releaseOnce sync.Once
}

// Commit records the new file version and mutation record for this lease.
func (l *WriteLease) Commit(newVersion, changeType string) {
	if l == nil || l.guard == nil || l.key == "" {
		return
	}
	l.guard.commitLease(l.key, l.owner, l.displayPath, l.token, newVersion, changeType)
}

// Release relinquishes the active write lease idempotently.
func (l *WriteLease) Release() {
	if l == nil || l.guard == nil || l.key == "" {
		return
	}
	l.releaseOnce.Do(func() {
		l.guard.releaseLease(l.key, l.token)
	})
}

// RecordRead records the latest version observed by owner for absPath so if
// another actor commits a newer version before owner writes, BeginWrite catches
// the stale write cleanly.
func (g *WriteGuard) RecordRead(owner, absPath, version string) {
	if g == nil || strings.TrimSpace(absPath) == "" || strings.TrimSpace(version) == "" {
		return
	}
	owner = normalizeWriteOwner(owner)
	key := CanonicalWriteKey(absPath)
	g.mu.Lock()
	g.recordReadLocked(owner, key, strings.TrimSpace(version))
	g.mu.Unlock()
}

// ForgetOwner removes cached read baselines for a finished writer owner (such as
// a terminated subagent task) so WriteGuard memory stays bounded over long sessions (#464).
func (g *WriteGuard) ForgetOwner(owner string) {
	if g == nil {
		return
	}
	norm := normalizeWriteOwner(owner)
	g.mu.Lock()
	delete(g.ownerReads, norm)
	g.mu.Unlock()
}

const (
	maxWriteGuardOwners        = 64
	maxWriteGuardReadsPerOwner = 512
)

func (g *WriteGuard) recordReadLocked(owner, key, version string) {
	if g.ownerReads == nil {
		g.ownerReads = make(map[string]map[string]string)
	}
	if _, exists := g.ownerReads[owner]; !exists && len(g.ownerReads) >= maxWriteGuardOwners {
		for oldOwner := range g.ownerReads {
			if oldOwner != owner && oldOwner != "parent" && oldOwner != "user" {
				delete(g.ownerReads, oldOwner)
				break
			}
		}
	}
	reads := g.ownerReads[owner]
	if reads == nil {
		reads = make(map[string]string)
		g.ownerReads[owner] = reads
	}
	if _, exists := reads[key]; !exists && len(reads) >= maxWriteGuardReadsPerOwner {
		for oldKey := range reads {
			delete(reads, oldKey)
			break
		}
	}
	reads[key] = version
}

// CheckConflict performs a non-mutating conflict check for owner against absPath
// and optional expectedVersion (e.g., before committing an approval).
func (g *WriteGuard) CheckConflict(owner, absPath, displayPath, expectedVersion string) error {
	if g == nil || strings.TrimSpace(absPath) == "" {
		return nil
	}
	owner = normalizeWriteOwner(owner)
	key := CanonicalWriteKey(absPath)
	disp := displayPath
	if disp == "" {
		disp = filepath.ToSlash(absPath)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.checkConflictLocked(owner, key, disp, strings.TrimSpace(expectedVersion))
}

// RecordApprovedBaseline atomically verifies there is no write conflict against
// expectedVersion and records expectedVersion as owner's observed read baseline
// under a single lock so any concurrent write committing between approval and
// BeginWrite is guaranteed to fail with *WriteConflictError (#463).
func (g *WriteGuard) RecordApprovedBaseline(owner, absPath, displayPath, expectedVersion string) error {
	if g == nil || strings.TrimSpace(absPath) == "" {
		return nil
	}
	owner = normalizeWriteOwner(owner)
	key := CanonicalWriteKey(absPath)
	disp := displayPath
	if disp == "" {
		disp = filepath.ToSlash(absPath)
	}
	ver := strings.TrimSpace(expectedVersion)
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.checkConflictLocked(owner, key, disp, ver); err != nil {
		return err
	}
	if ver != "" {
		g.recordReadLocked(owner, key, ver)
	}
	return nil
}

// CurrentSeq returns the latest committed mutation sequence number (0 if none).
func (g *WriteGuard) CurrentSeq() uint64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	seq := g.nextSeq
	g.mu.Unlock()
	return seq
}

// BeginWrite attempts to claim an exclusive in-flight write lease on absPath
// for owner. If another owner currently holds an active write lease on the same
// canonical path, or if a newer version was committed since expectedVersion (or
// owner's last read version), BeginWrite fails immediately with *WriteConflictError.
func (g *WriteGuard) BeginWrite(owner, absPath, displayPath, expectedVersion string) (*WriteLease, error) {
	if g == nil || strings.TrimSpace(absPath) == "" {
		return &WriteLease{}, nil
	}
	owner = normalizeWriteOwner(owner)
	key := CanonicalWriteKey(absPath)
	disp := displayPath
	if disp == "" {
		disp = filepath.ToSlash(absPath)
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	if err := g.checkConflictLocked(owner, key, disp, strings.TrimSpace(expectedVersion)); err != nil {
		return nil, err
	}

	g.nextToken++
	tok := g.nextToken
	g.active[key] = activeWriteEntry{
		owner:     owner,
		token:     tok,
		startedAt: time.Now().UTC(),
	}
	return &WriteLease{
		guard:       g,
		key:         key,
		owner:       owner,
		displayPath: disp,
		token:       tok,
	}, nil
}

func (g *WriteGuard) checkConflictLocked(owner, key, disp, expectedVersion string) error {
	if cur, busy := g.active[key]; busy {
		return &WriteConflictError{
			Path:             disp,
			RequestingOwner:  owner,
			ConflictingOwner: cur.owner,
			Reason:           "another task or turn is currently writing the same file",
		}
	}
	if comm, hasComm := g.committed[key]; hasComm && comm.version != "" {
		if expectedVersion != "" && comm.version != expectedVersion {
			return &WriteConflictError{
				Path:             disp,
				RequestingOwner:  owner,
				ConflictingOwner: comm.owner,
				ExpectedVersion:  expectedVersion,
				CurrentVersion:   comm.version,
				Reason:           "file version changed due to another writer; re-read before writing",
			}
		}
		if expectedVersion == "" && comm.owner != owner {
			if reads := g.ownerReads[owner]; reads != nil {
				if seenVer, ok := reads[key]; ok && seenVer != "" && seenVer != comm.version {
					return &WriteConflictError{
						Path:             disp,
						RequestingOwner:  owner,
						ConflictingOwner: comm.owner,
						ExpectedVersion:  seenVer,
						CurrentVersion:   comm.version,
						Reason:           "file was modified by another writer since last read; re-read before writing",
					}
				}
			}
		}
	}
	return nil
}

func (g *WriteGuard) commitLease(key, owner, displayPath string, token uint64, newVersion, changeType string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if cur, ok := g.active[key]; ok && cur.token != token {
		return
	}
	g.nextSeq++
	seq := g.nextSeq
	ver := strings.TrimSpace(newVersion)
	if ver != "" {
		g.committed[key] = committedVersionEntry{
			version: ver,
			owner:   owner,
			seq:     seq,
		}
		g.recordReadLocked(owner, key, ver)
	}
	if changeType == "" {
		changeType = "modified"
	}
	rec := WriteMutationRecord{
		Seq:         seq,
		Owner:       owner,
		Path:        key,
		DisplayPath: displayPath,
		Version:     ver,
		ChangeType:  changeType,
		Timestamp:   time.Now().UTC(),
	}
	g.mutations = append(g.mutations, rec)
	if g.maxMutations > 0 && len(g.mutations) > g.maxMutations {
		g.mutations = g.mutations[len(g.mutations)-g.maxMutations:]
	}
}

func (g *WriteGuard) releaseLease(key string, token uint64) {
	g.mu.Lock()
	if cur, ok := g.active[key]; ok && cur.token == token {
		delete(g.active, key)
	}
	g.mu.Unlock()
}

// CommittedVersion returns the last committed version and writer owner for absPath.
func (g *WriteGuard) CommittedVersion(absPath string) (version, owner string, ok bool) {
	if g == nil || strings.TrimSpace(absPath) == "" {
		return "", "", false
	}
	key := CanonicalWriteKey(absPath)
	g.mu.Lock()
	comm, found := g.committed[key]
	g.mu.Unlock()
	if !found {
		return "", "", false
	}
	return comm.version, comm.owner, true
}

// RecentMutations returns a chronological copy of committed write mutations.
func (g *WriteGuard) RecentMutations() []WriteMutationRecord {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	out := slices.Clone(g.mutations)
	g.mu.Unlock()
	return out
}

func normalizeWriteOwner(owner string) string {
	s := strings.TrimSpace(owner)
	if s == "" {
		return "parent"
	}
	return s
}
