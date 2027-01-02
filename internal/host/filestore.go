package host

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultArchiveRetention is the default retention window for cold disk archives (7 days).
	DefaultArchiveRetention = 7 * 24 * time.Hour

	// DefaultAutoPruneInterval bounds how often Save triggers a background-free lazy prune pass.
	DefaultAutoPruneInterval = time.Hour

	// ArchiveSchemaVersion is the on-disk JSON envelope schema version for FileArchiveStore.
	ArchiveSchemaVersion = 1

	archiveDirPerm  = 0o700
	archiveFilePerm = 0o600
)

// DefaultArchiveDir returns the default cold archive root directory (~/.doro/sessions).
func DefaultArchiveDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("host: resolve user home dir for archives: %w", err)
	}
	return filepath.Join(home, ".doro", "sessions"), nil
}

// ResolveWorkspaceDir pins a configured root once, before entering a VM.
// Leave an absent root empty so that a preset can choose its own default.
func ResolveWorkspaceDir(dir string) string {
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return filepath.Clean(dir)
}

// NamespaceForWorkspaces derives a deterministic, path-safe namespace identifier from
// a set of workspace directories so same-name sessions (e.g. "main") in different
// projects never collide across restarts.
func NamespaceForWorkspaces(workspaces ...string) string {
	var cleaned []string
	seen := make(map[string]struct{}, len(workspaces))
	for _, raw := range workspaces {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		s := filepath.ToSlash(ResolveWorkspaceDir(raw))
		if runtime.GOOS == "windows" {
			s = strings.ToLower(s)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		cleaned = append(cleaned, s)
	}
	if len(cleaned) == 0 {
		return ""
	}
	slices.Sort(cleaned)
	h := sha256.New()
	for _, ws := range cleaned {
		h.Write([]byte(ws))
		h.Write([]byte{0})
	}
	return "ws_" + hex.EncodeToString(h.Sum(nil))[:16]
}

var (
	defaultSecretEnvExactKeys = map[string]struct{}{
		"DATABASE_URL": {},
		"REDIS_URL":    {},
		"MONGO_URI":    {},
		"MONGODB_URI":  {},
	}

	defaultSecretEnvSegments = map[string]struct{}{
		"SECRET":      {},
		"SECRETS":     {},
		"TOKEN":       {},
		"TOKENS":      {},
		"PASSWORD":    {},
		"PASSWD":      {},
		"CREDENTIAL":  {},
		"CREDENTIALS": {},
		"AUTH":        {},
		"PAT":         {},
		"APIKEY":      {},
		"PRIVATE":     {},
	}

	defaultSecretEnvSegmentPairs = [][2]string{
		{"API", "KEY"},
		{"PRIVATE", "KEY"},
		{"ACCESS", "KEY"},
		{"CLIENT", "SECRET"},
		{"SIGNING", "KEY"},
		{"WEBHOOK", "URL"},
	}
)

// IsSecretEnvKey reports whether an environment variable name looks like a secret
// that must be stripped before persisting logical session Env overrides to disk.
// Matching operates on underscore/hyphen word segments (so normal variables such as
// GIT_AUTHOR_NAME or TOKENIZERS_PARALLELISM are NOT falsely stripped).
func IsSecretEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if _, exact := defaultSecretEnvExactKeys[upper]; exact {
		return true
	}
	segments := strings.FieldsFunc(upper, func(r rune) bool {
		return r == '_' || r == '-'
	})
	for i, seg := range segments {
		if _, hit := defaultSecretEnvSegments[seg]; hit {
			return true
		}
		if i+1 < len(segments) {
			next := segments[i+1]
			for _, pair := range defaultSecretEnvSegmentPairs {
				if seg == pair[0] && next == pair[1] {
					return true
				}
			}
		}
	}
	return false
}

func filterSecretEnvWithAllow(env map[string]string, customFilter func(string) bool, extraSecretKeys, allowKeys []string) (filtered map[string]string, strippedKeys []string) {
	if len(env) == 0 {
		return nil, nil
	}
	extraSet := make(map[string]struct{}, len(extraSecretKeys))
	for _, k := range extraSecretKeys {
		norm := strings.ToUpper(strings.TrimSpace(k))
		if norm != "" {
			extraSet[norm] = struct{}{}
		}
	}
	allowSet := make(map[string]struct{}, len(allowKeys))
	for _, k := range allowKeys {
		norm := strings.ToUpper(strings.TrimSpace(k))
		if norm != "" {
			allowSet[norm] = struct{}{}
		}
	}

	filtered = make(map[string]string, len(env))
	for k, v := range env {
		norm := strings.ToUpper(strings.TrimSpace(k))
		if _, allowed := allowSet[norm]; allowed {
			filtered[k] = v
			continue
		}
		_, isExtra := extraSet[norm]
		if isExtra || IsSecretEnvKey(k) || (customFilter != nil && customFilter(k)) {
			strippedKeys = append(strippedKeys, k)
			continue
		}
		filtered[k] = v
	}
	if len(filtered) == 0 {
		filtered = nil
	}
	if len(strippedKeys) > 0 {
		slices.Sort(strippedKeys)
	}
	return filtered, strippedKeys
}

// FileArchiveStoreConfig configures FileArchiveStore.
type FileArchiveStoreConfig struct {
	// Dir is the root directory for persisted archives.
	// Empty uses DefaultArchiveDir() (~/.doro/sessions/) unless Disabled is true.
	Dir string

	// Disabled turns off all disk persistence (no directories or files are created or read).
	// Save still inspects VM bindings/snapshots in-memory so session.archive()/restore()
	// remain usable within a single process lifetime.
	Disabled bool

	// Retention controls how long persisted archives remain valid after ArchivedAt.
	// Zero disables expiration (keep indefinitely); negative values are rejected.
	// DefaultFileArchiveStoreConfig sets this to DefaultArchiveRetention (7 days).
	Retention time.Duration

	// AutoPruneInterval throttles lazy expired-archive cleanup triggered by Save.
	// Zero disables automatic pruning on Save (call PruneExpired explicitly; Load still
	// rejects and removes any expired archive it encounters). Negative values are rejected.
	AutoPruneInterval time.Duration

	// SnapshotPolicy bounds per-variable and per-session JSON value snapshots.
	SnapshotPolicy SnapshotPolicy

	// EnvFilter optionally marks additional env keys as secret (stripped before disk write).
	EnvFilter func(key string) bool

	// ExtraSecretKeys lists additional case-insensitive env key names to strip before disk write.
	ExtraSecretKeys []string

	// AllowEnvKeys lists case-insensitive env key names explicitly allowed to persist
	// even if they would otherwise match the default secret filter.
	AllowEnvKeys []string

	// Clock optionally supplies the time source (defaults to time.Now) for deterministic tests.
	Clock func() time.Time
}

// DefaultFileArchiveStoreConfig returns the recommended cold archive configuration
// (Retention: 7 days, AutoPruneInterval: 1h, SnapshotPolicy: 1 MiB / 8 MiB).
func DefaultFileArchiveStoreConfig() FileArchiveStoreConfig {
	return FileArchiveStoreConfig{
		Retention:         DefaultArchiveRetention,
		AutoPruneInterval: DefaultAutoPruneInterval,
		SnapshotPolicy:    DefaultSnapshotPolicy(),
	}
}

type diskArchiveEnvelope struct {
	Version         int              `json:"version"`
	BoundaryVersion int              `json:"boundary_version,omitempty"`
	ArchivedAt      time.Time        `json:"archived_at,omitempty"`
	Session         PersistedSession `json:"session"`
}

// FileArchiveStore persists archived logical sessions as atomic JSON files scoped by
// hashed (Namespace, Name) under ~/.doro/sessions/ (or a configured directory).
type FileArchiveStore struct {
	dir               string
	disabled          bool
	retention         time.Duration
	autoPruneInterval time.Duration
	snapshotPolicy    SnapshotPolicy
	envFilter         func(string) bool
	extraSecretKeys   []string
	allowEnvKeys      []string
	clock             func() time.Time

	// Lock order: pruneMu -> mu -> indexMu.
	pruneMu   sync.Mutex
	mu        sync.RWMutex
	lastPrune time.Time

	indexMu sync.RWMutex
	idx     archiveIndex
}

// NewFileArchiveStore validates cfg and creates a ready FileArchiveStore.
func NewFileArchiveStore(cfg FileArchiveStoreConfig) (*FileArchiveStore, error) {
	if cfg.Retention < 0 {
		return nil, fmt.Errorf("host: invalid archive Retention %s: must be >= 0", cfg.Retention)
	}
	if cfg.AutoPruneInterval < 0 {
		return nil, fmt.Errorf("host: invalid AutoPruneInterval %s: must be >= 0", cfg.AutoPruneInterval)
	}
	if err := cfg.SnapshotPolicy.validate(); err != nil {
		return nil, err
	}

	dir := strings.TrimSpace(cfg.Dir)
	if !cfg.Disabled && dir == "" {
		var err error
		dir, err = DefaultArchiveDir()
		if err != nil {
			return nil, err
		}
	}

	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}

	return &FileArchiveStore{
		dir:               dir,
		disabled:          cfg.Disabled,
		retention:         cfg.Retention,
		autoPruneInterval: cfg.AutoPruneInterval,
		snapshotPolicy:    cfg.SnapshotPolicy,
		envFilter:         cfg.EnvFilter,
		extraSecretKeys:   append([]string(nil), cfg.ExtraSecretKeys...),
		allowEnvKeys:      append([]string(nil), cfg.AllowEnvKeys...),
		clock:             clk,
	}, nil
}

// Dir returns the configured archive root directory (empty if Disabled with no explicit Dir).
func (s *FileArchiveStore) Dir() string {
	return s.dir
}

// Disabled reports whether disk persistence is disabled.
func (s *FileArchiveStore) Disabled() bool {
	return s.disabled
}

// Save inspects any live vm for top-level bindings and bounded JSON snapshots, strips
// secret environment keys before disk persistence, atomically writes the archive file
// (unless Disabled), and returns the enriched *ArchiveRecord.
func (s *FileArchiveStore) Save(ctx context.Context, snap PersistedSession, vm VM) (*ArchiveRecord, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	key := snap.Key.Normalize()
	if err := key.Validate(); err != nil {
		return nil, err
	}
	snap.Key = key

	rec := *cloneArchiveRecord(&snap.Archive)
	if rec.ArchivedAt.IsZero() {
		rec.ArchivedAt = s.clock()
	}

	// Inspect live VM bindings & optional value snapshots outside the store lock.
	// Degrade gracefully on non-context inspection errors so logical metadata, CWD,
	// Env, and History are still persisted cleanly.
	if vm != nil {
		bindings, snapshots, err := InspectAndExtractArchive(ctx, vm, s.snapshotPolicy)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("host: inspect VM slots for archive %q: %w", key, err)
			}
			note := fmt.Sprintf("slot inspection skipped: %v", err)
			if rec.Note == "" {
				rec.Note = note
			} else {
				rec.Note += "; " + note
			}
		} else {
			if len(bindings) > 0 {
				rec.Bindings = bindings
			}
			if len(snapshots) > 0 {
				rec.Snapshots = snapshots
			}
		}
	}

	// Filter secret env keys before persisting to disk.
	filteredEnv, strippedKeys := filterSecretEnvWithAllow(snap.Env, s.envFilter, s.extraSecretKeys, s.allowEnvKeys)
	if len(strippedKeys) > 0 {
		rec.FilteredEnvKeys = strippedKeys
	}
	snap.Env = filteredEnv
	snap.Archive = rec

	if s.disabled {
		return &rec, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	env := diskArchiveEnvelope{
		Version:         ArchiveSchemaVersion,
		BoundaryVersion: scopeVersionFromNamespace(key.Namespace),
		ArchivedAt:      rec.ArchivedAt,
		Session:         snap,
	}
	// Encoder keeps the trailing newline without indenting the entire
	// history and every value snapshot on each save.
	var payload bytes.Buffer
	if err := json.NewEncoder(&payload).Encode(env); err != nil {
		return nil, fmt.Errorf("host: marshal archive %q: %w", key, err)
	}

	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, err
	}

	scopePath, filePath := s.pathsForKey(key)
	scopeDir := filepath.Base(scopePath)
	preDirInfo, preDirErr := os.Stat(scopePath)
	var preRootInfo os.FileInfo
	var preRootErr error
	needRootStat := s.needsRootStatOnSave(scopeDir)
	if needRootStat {
		preRootInfo, preRootErr = os.Stat(s.dir)
	}
	if err := os.MkdirAll(scopePath, archiveDirPerm); err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("host: create archive dir: %w", err)
	}
	payloadBytes := payload.Bytes()
	if err := writeFileAtomic(scopePath, filePath, payloadBytes); err != nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("host: write archive %q: %w", key, err)
	}
	fileInfo, fErr := os.Lstat(filePath)
	dirInfo, dErr := os.Stat(scopePath)
	var rootInfo os.FileInfo
	var rErr error
	if needRootStat {
		rootInfo, rErr = os.Stat(s.dir)
	}
	s.indexRecordSave(scopeDir, filepath.Base(filePath), filePath, env, int64(len(payloadBytes)), fileInfo, fErr, preDirInfo, preDirErr, dirInfo, dErr, preRootInfo, preRootErr, rootInfo, rErr)

	shouldPrune := false
	if s.retention > 0 && s.autoPruneInterval > 0 {
		now := s.clock()
		if s.lastPrune.IsZero() || now.Sub(s.lastPrune) >= s.autoPruneInterval {
			shouldPrune = true
		}
	}
	s.mu.Unlock()

	// Lazy throttled pruning of expired archives on disk outside s.mu.
	// TryLock ensures overlapping saves skip redundant prune passes without blocking.
	if shouldPrune && s.pruneMu.TryLock() {
		defer s.pruneMu.Unlock()
		s.mu.Lock()
		now := s.clock()
		runPrune := s.lastPrune.IsZero() || now.Sub(s.lastPrune) >= s.autoPruneInterval
		s.mu.Unlock()
		if runPrune {
			if _, err := s.pruneExpiredUnlocked(ctx, now); err == nil {
				s.mu.Lock()
				if s.lastPrune.IsZero() || now.After(s.lastPrune) {
					s.lastPrune = now
				}
				s.mu.Unlock()
			}
		}
	}

	return &rec, nil
}

// Load retrieves a persisted archive for key. Returns (nil, nil) if disabled, absent,
// or expired (expired files are deleted automatically on load).
func (s *FileArchiveStore) Load(ctx context.Context, key SessionKey) (*PersistedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return nil, err
	}
	if s.disabled {
		return nil, nil
	}

	_, filePath := s.pathsForKey(key)
	raw, info, err := s.readArchiveFile(ctx, filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, errNonRegularArchive) {
			return nil, nil
		}
		return nil, fmt.Errorf("host: read archive %q: %w", key, err)
	}

	var env diskArchiveEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Version != ArchiveSchemaVersion {
		// Remove corrupt or incompatible archive files so a damaged file never permanently
		// bricks wake-up or CloseSession for this session key.
		_, _ = s.removeIfUnchanged(filePath, info, true)
		return nil, nil
	}
	if !archiveBoundaryMatches(key.Namespace, env.BoundaryVersion) {
		return nil, nil
	}
	if env.Session.Key.Normalize() != key {
		// Defensive hash-collision guard.
		return nil, nil
	}

	if s.isExpired(env.Session.Archive.ArchivedAt, s.clock()) {
		_, _ = s.removeIfUnchanged(filePath, info, true)
		return nil, nil
	}

	// Unmarshal allocated a fresh session, including each RawMessage. No
	// other reader can observe these buffers, so compact them in place in
	// the map without cloning the entire archive first.
	for name, raw := range env.Session.Archive.Snapshots {
		// Scalars and values without whitespace are already compact.
		if len(raw) == 0 || (raw[0] != '{' && raw[0] != '[') || !bytes.ContainsAny(raw, " \n\r\t") {
			continue
		}
		var buf bytes.Buffer
		if json.Compact(&buf, raw) == nil {
			env.Session.Archive.Snapshots[name] = buf.Bytes()
		}
	}
	return &env.Session, nil
}

// Delete removes any persisted archive for key. Idempotent when absent or disabled.
func (s *FileArchiveStore) Delete(ctx context.Context, key SessionKey) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	key = key.Normalize()
	if err := key.Validate(); err != nil {
		return err
	}
	if s.disabled {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	scopePath, filePath := s.pathsForKey(key)
	preDirInfo, preDirErr := os.Stat(scopePath)
	preRootInfo, preRootErr := os.Stat(s.dir)
	if err := os.Remove(filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("host: delete archive %q: %w", key, err)
	}
	removeDirIfEmpty(scopePath)
	dirInfo, dErr := os.Stat(scopePath)
	rootInfo, rErr := os.Stat(s.dir)
	s.indexRecordDelete(filepath.Base(scopePath), filepath.Base(filePath), preDirInfo, preDirErr, dirInfo, dErr, preRootInfo, preRootErr, rootInfo, rErr)
	return nil
}

// PruneExpired scans the archive root directory, deletes all archive files older than
// Retention, removes empty scope directories, and returns the number of pruned archives.
func (s *FileArchiveStore) PruneExpired(ctx context.Context) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if s.disabled || s.retention <= 0 {
		return 0, nil
	}

	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()

	if err := ctx.Err(); err != nil {
		return 0, err
	}

	now := s.clock()
	pruned, err := s.pruneExpiredUnlocked(ctx, now)
	if err == nil {
		s.mu.Lock()
		if s.lastPrune.IsZero() || now.After(s.lastPrune) {
			s.lastPrune = now
		}
		s.mu.Unlock()
	}
	return pruned, err
}

// List returns all non-expired persisted archives belonging to namespace, sorted by Name.
func (s *FileArchiveStore) List(ctx context.Context, namespace string) ([]PersistedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.disabled {
		return nil, nil
	}

	ns := strings.TrimSpace(namespace)
	_, scopePath := s.resolveScopePath(ns)
	return s.listScope(ctx, scopePath, &ns)
}

// ListAll returns all non-expired persisted archives across all namespaces,
// sorted by Namespace then Name.
func (s *FileArchiveStore) ListAll(ctx context.Context) ([]PersistedSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.disabled {
		return nil, nil
	}

	scopeDirs, err := s.listArchiveScopeDirs()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("host: read archive root dir: %w", err)
	}

	var out []PersistedSession
	for _, scopeDir := range scopeDirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		scopePath := filepath.Join(s.dir, scopeDir)
		items, err := s.listScope(ctx, scopePath, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, items...)
	}

	slices.SortFunc(out, func(a, b PersistedSession) int {
		if c := cmp.Compare(a.Key.Namespace, b.Key.Namespace); c != 0 {
			return c
		}
		return cmp.Compare(a.Key.Name, b.Key.Name)
	})
	return out, nil
}

func (s *FileArchiveStore) listArchiveScopeDirs() ([]string, error) {
	rootInfo, err := os.Stat(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.indexDropAll()
		}
		return nil, err
	}
	wallNow := time.Now()
	if !isRacyModTime(rootInfo.ModTime(), wallNow) {
		s.indexMu.RLock()
		if s.idx.root.complete && s.idx.root.dirModTime.Equal(rootInfo.ModTime()) {
			dirs := slices.Clone(s.idx.root.scopeDirs)
			s.indexMu.RUnlock()
			return dirs, nil
		}
		s.indexMu.RUnlock()
	}

	startGen := s.currentIndexGen()
	entries, err := s.readScopeEntries(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.indexDropAll()
		}
		return nil, err
	}
	dirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && isArchiveScopeDir(entry.Name()) {
			dirs = append(dirs, entry.Name())
		}
	}
	if postInfo, pErr := os.Stat(s.dir); pErr == nil && postInfo.ModTime().Equal(rootInfo.ModTime()) {
		s.indexStoreRoot(rootInfo.ModTime(), slices.Clone(dirs), startGen)
	}
	return dirs, nil
}

func (s *FileArchiveStore) tryListScopeFromIndex(ctx context.Context, scopePath, scopeDir string, wantNamespace *string, dirModTime, wallNow, now time.Time) ([]PersistedSession, bool, error) {
	if isRacyModTime(dirModTime, wallNow) {
		return nil, false, nil
	}
	type cachedItem struct {
		fullPath string
		size     int64
		modTime  time.Time
		entry    *cachedSessionEntry
	}

	s.indexMu.RLock()
	sc := s.idx.scopes[scopeDir]
	if sc == nil || !sc.complete || sc.headerOnlyCount > 0 || !sc.dirModTime.Equal(dirModTime) || sc.isAnyFileRacy(wallNow) {
		s.indexMu.RUnlock()
		return nil, false, nil
	}
	items := make([]cachedItem, 0, len(sc.files))
	for fileName, m := range sc.files {
		if m.version != ArchiveSchemaVersion {
			continue
		}
		if s.isExpired(m.archivedAt, now) {
			// Expired file needs on-disk cleanup via removeIfUnchanged.
			s.indexMu.RUnlock()
			return nil, false, nil
		}
		if !m.valid {
			// Preserve cold listScope parity for v1 archives with filename/key mismatch.
			s.indexMu.RUnlock()
			return nil, false, nil
		}
		if wantNamespace != nil && m.key.Namespace != *wantNamespace {
			continue
		}
		if !archiveBoundaryMatches(m.key.Namespace, m.boundaryVersion) {
			continue
		}
		ce := s.idx.sessionCache[sessionCacheKey{scopeDir: scopeDir, fileName: fileName}]
		if ce == nil || ce.size != m.size || !ce.modTime.Equal(m.modTime) {
			s.indexMu.RUnlock()
			return nil, false, nil
		}
		fp := m.fullPath
		if fp == "" {
			fp = filepath.Join(scopePath, fileName)
		}
		items = append(items, cachedItem{
			fullPath: fp,
			size:     m.size,
			modTime:  m.modTime,
			entry:    ce,
		})
	}
	s.indexMu.RUnlock()

	out := make([]PersistedSession, 0, len(items))
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		linfo, err := os.Lstat(it.fullPath)
		if err != nil || !linfo.Mode().IsRegular() ||
			linfo.Size() != it.size || !linfo.ModTime().Equal(it.modTime) ||
			isRacyModTime(linfo.ModTime(), wallNow) {
			return nil, false, nil
		}
		out = append(out, clonePersistedSession(it.entry.session))
	}
	if len(out) == 0 {
		s.mu.Lock()
		removeDirIfEmpty(scopePath)
		s.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b PersistedSession) int {
		return cmp.Compare(a.Key.Name, b.Key.Name)
	})
	return out, true, nil
}

func (s *FileArchiveStore) listScope(ctx context.Context, scopePath string, wantNamespace *string) ([]PersistedSession, error) {
	scopeDir := filepath.Base(scopePath)
	dirInfo, err := os.Stat(scopePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.indexDropScope(scopeDir)
			return nil, nil
		}
		return nil, fmt.Errorf("host: read archive scope dir: %w", err)
	}

	wallNow := time.Now()
	now := s.clock()
	if cached, ok, err := s.tryListScopeFromIndex(ctx, scopePath, scopeDir, wantNamespace, dirInfo.ModTime(), wallNow, now); err != nil {
		return nil, err
	} else if ok {
		return cached, nil
	}

	startGen := s.currentIndexGen()
	files, err := s.readScopeEntries(scopePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.indexDropScope(scopeDir)
			return nil, nil
		}
		return nil, fmt.Errorf("host: read archive scope dir: %w", err)
	}

	var out []PersistedSession
	newFiles := make(map[string]*archiveFileMeta, len(files))
	complete := true
	removedAny := false

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := f.Name()
		if f.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		if !f.Type().IsRegular() {
			continue
		}
		fullPath := filepath.Join(scopePath, name)
		info, iErr := f.Info()
		if iErr == nil && !isRacyModTime(info.ModTime(), wallNow) {
			if ce, ok := s.getCachedSession(scopeDir, name, info.Size(), info.ModTime()); ok {
				if !s.isExpired(ce.session.Archive.ArchivedAt, now) {
					normKey := ce.session.Key.Normalize()
					meta := &archiveFileMeta{
						fullPath:        fullPath,
						size:            info.Size(),
						modTime:         info.ModTime(),
						version:         ArchiveSchemaVersion,
						boundaryVersion: ce.boundaryVersion,
						archivedAt:      ce.session.Archive.ArchivedAt,
						pruneArchivedAt: ce.pruneArchivedAt,
					}
					if normKey.Validate() == nil && archiveBoundaryMatches(normKey.Namespace, ce.boundaryVersion) && sessionFileName(normKey.Name) == name {
						meta.valid = true
						meta.sessionID = ce.session.SessionID
						meta.key = normKey
					}
					newFiles[name] = meta
					if (wantNamespace == nil || normKey.Namespace == *wantNamespace) && archiveBoundaryMatches(normKey.Namespace, ce.boundaryVersion) {
						out = append(out, clonePersistedSession(ce.session))
					}
					continue
				}
			}
		}

		raw, fileInfo, err := s.readArchiveFile(ctx, fullPath)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errNonRegularArchive) {
				complete = false
			}
			continue
		}
		var env diskArchiveEnvelope
		if err := json.Unmarshal(raw, &env); err != nil || env.Version != ArchiveSchemaVersion {
			newFiles[name] = &archiveFileMeta{
				size:    fileInfo.Size(),
				modTime: fileInfo.ModTime(),
				version: env.Version,
			}
			continue
		}
		if s.isExpired(env.Session.Archive.ArchivedAt, now) {
			if removed, _ := s.removeIfUnchanged(fullPath, fileInfo, false); removed {
				removedAny = true
			} else {
				complete = false
			}
			continue
		}
		normKey := env.Session.Key.Normalize()
		pruneAt := env.ArchivedAt
		if pruneAt.IsZero() {
			pruneAt = env.Session.Archive.ArchivedAt
		}
		meta := &archiveFileMeta{
			fullPath:        fullPath,
			size:            fileInfo.Size(),
			modTime:         fileInfo.ModTime(),
			version:         env.Version,
			boundaryVersion: env.BoundaryVersion,
			archivedAt:      env.Session.Archive.ArchivedAt,
			pruneArchivedAt: pruneAt,
		}
		if normKey.Validate() == nil && archiveBoundaryMatches(normKey.Namespace, env.BoundaryVersion) && sessionFileName(normKey.Name) == name {
			meta.valid = true
			meta.sessionID = env.Session.SessionID
			meta.key = normKey
		}
		newFiles[name] = meta
		s.putCachedSession(scopeDir, name, fileInfo.Size(), fileInfo.ModTime(), env.BoundaryVersion, pruneAt, env.Session, startGen)

		if wantNamespace != nil && normKey.Namespace != *wantNamespace {
			continue
		}
		if !archiveBoundaryMatches(normKey.Namespace, env.BoundaryVersion) {
			continue
		}
		out = append(out, env.Session)
	}
	if len(out) == 0 {
		s.mu.Lock()
		removeDirIfEmpty(scopePath)
		s.mu.Unlock()
		if _, err := os.Stat(scopePath); errors.Is(err, os.ErrNotExist) {
			s.indexDropScope(scopeDir)
		}
	} else if complete && !removedAny {
		if postInfo, pErr := os.Stat(scopePath); pErr == nil && postInfo.ModTime().Equal(dirInfo.ModTime()) {
			s.indexStoreScope(scopeDir, dirInfo.ModTime(), newFiles, true, startGen)
		}
	}

	slices.SortFunc(out, func(a, b PersistedSession) int {
		return cmp.Compare(a.Key.Name, b.Key.Name)
	})
	return out, nil
}

func (s *FileArchiveStore) pruneExpiredUnlocked(ctx context.Context, now time.Time) (int, error) {
	scopeDirs, err := s.listArchiveScopeDirs()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("host: read archive root for prune: %w", err)
	}

	wallNow := time.Now()
	pruned := 0
	var firstErr error
	for _, scopeDir := range scopeDirs {
		if err := ctx.Err(); err != nil {
			return pruned, err
		}
		scopePath := filepath.Join(s.dir, scopeDir)
		dirInfo, err := os.Stat(scopePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				s.indexDropScope(scopeDir)
			} else if firstErr == nil {
				firstErr = err
			}
			continue
		}

		// Fast path: if scope directory and all indexed files are unchanged and non-racy,
		// skip the entire scope in O(1) when no entry is expired, or touch only expired entries.
		if handled, n, err := s.tryPruneScopeFromIndex(ctx, scopePath, scopeDir, dirInfo.ModTime(), wallNow, now); handled {
			pruned += n
			if err != nil {
				if ctx.Err() != nil {
					return pruned, err
				}
				if firstErr == nil {
					firstErr = err
				}
			}
			continue
		}

		startGen := s.currentIndexGen()
		files, err := s.readScopeEntries(scopePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				s.indexDropScope(scopeDir)
			} else if firstErr == nil {
				firstErr = err
			}
			continue
		}

		var oldFiles map[string]*archiveFileMeta
		s.indexMu.RLock()
		if sc := s.idx.scopes[scopeDir]; sc != nil && len(sc.files) > 0 {
			oldFiles = make(map[string]*archiveFileMeta, len(sc.files))
			for k, v := range sc.files {
				oldFiles[k] = v
			}
		}
		s.indexMu.RUnlock()

		newFiles := make(map[string]*archiveFileMeta, len(files))
		complete := true
		prunedInScope := 0

		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return pruned, err
			}
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".json") {
				continue
			}
			if !f.Type().IsRegular() {
				continue
			}
			fullPath := filepath.Join(scopePath, name)
			info, iErr := f.Info()
			prev := oldFiles[name]
			if iErr == nil && prev != nil && prev.size == info.Size() && prev.modTime.Equal(info.ModTime()) && !isRacyModTime(info.ModTime(), wallNow) {
				if prev.version != ArchiveSchemaVersion || !s.isExpired(prev.pruneArchivedAt, now) {
					newFiles[name] = prev
					continue
				}
				// Indexed entry is expired: verify header & FileInfo on disk before unlinking.
				origInfo, version, archivedAt, err := s.readArchiveHeader(fullPath)
				if err != nil || version != ArchiveSchemaVersion {
					if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errNonRegularArchive) {
						complete = false
					}
					continue
				}
				if s.isExpired(archivedAt, now) {
					if removed, err := s.removeIfUnchanged(fullPath, origInfo, false); removed {
						pruned++
						prunedInScope++
						continue
					} else if err != nil && firstErr == nil {
						firstErr = err
					}
				}
				newFiles[name] = &archiveFileMeta{
					size:            origInfo.Size(),
					modTime:         origInfo.ModTime(),
					headerOnly:      true,
					version:         version,
					pruneArchivedAt: archivedAt,
				}
				continue
			}

			origInfo, version, archivedAt, err := s.readArchiveHeader(fullPath)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errNonRegularArchive) {
					complete = false
				}
				continue
			}
			if version == ArchiveSchemaVersion && s.isExpired(archivedAt, now) {
				if removed, err := s.removeIfUnchanged(fullPath, origInfo, false); removed {
					pruned++
					prunedInScope++
					continue
				} else if err != nil && firstErr == nil {
					firstErr = err
				}
			}
			// Preserve full lookup metadata if the file stats match an existing full entry.
			if prev != nil && !prev.headerOnly && prev.size == origInfo.Size() && prev.modTime.Equal(origInfo.ModTime()) {
				newFiles[name] = prev
			} else {
				newFiles[name] = &archiveFileMeta{
					size:            origInfo.Size(),
					modTime:         origInfo.ModTime(),
					headerOnly:      true,
					version:         version,
					pruneArchivedAt: archivedAt,
				}
			}
		}

		if len(files) == 0 || prunedInScope > 0 {
			s.mu.Lock()
			removeDirIfEmpty(scopePath)
			s.mu.Unlock()
			if _, err := os.Stat(scopePath); errors.Is(err, os.ErrNotExist) {
				s.indexDropScope(scopeDir)
				continue
			}
		}
		if complete && prunedInScope == 0 {
			if postInfo, pErr := os.Stat(scopePath); pErr == nil && postInfo.ModTime().Equal(dirInfo.ModTime()) {
				s.indexStoreScope(scopeDir, dirInfo.ModTime(), newFiles, true, startGen)
			}
		}
	}
	return pruned, firstErr
}

func (s *FileArchiveStore) tryPruneScopeFromIndex(ctx context.Context, scopePath, scopeDir string, dirModTime, wallNow, now time.Time) (bool, int, error) {
	if isRacyModTime(dirModTime, wallNow) {
		return false, 0, nil
	}
	s.indexMu.RLock()
	sc := s.idx.scopes[scopeDir]
	if sc == nil || !sc.complete || !sc.dirModTime.Equal(dirModTime) || sc.isAnyFileRacy(wallNow) {
		s.indexMu.RUnlock()
		return false, 0, nil
	}
	if len(sc.files) == 0 {
		s.indexMu.RUnlock()
		s.mu.Lock()
		removeDirIfEmpty(scopePath)
		s.mu.Unlock()
		if _, err := os.Stat(scopePath); errors.Is(err, os.ErrNotExist) {
			s.indexDropScope(scopeDir)
		}
		return true, 0, nil
	}
	if sc.minPruneArchived.IsZero() || !s.isExpired(sc.minPruneArchived, now) {
		s.indexMu.RUnlock()
		return true, 0, nil
	}
	var expiredNames []string
	for name, m := range sc.files {
		if m.version == ArchiveSchemaVersion && s.isExpired(m.pruneArchivedAt, now) {
			expiredNames = append(expiredNames, name)
		}
	}
	s.indexMu.RUnlock()

	pruned := 0
	var firstErr error
	for _, name := range expiredNames {
		if err := ctx.Err(); err != nil {
			return true, pruned, err
		}
		fullPath := filepath.Join(scopePath, name)
		origInfo, version, archivedAt, err := s.readArchiveHeader(fullPath)
		if err != nil || version != ArchiveSchemaVersion {
			continue
		}
		if s.isExpired(archivedAt, now) {
			if removed, err := s.removeIfUnchanged(fullPath, origInfo, false); removed {
				pruned++
			} else if err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if pruned > 0 {
		s.mu.Lock()
		removeDirIfEmpty(scopePath)
		s.mu.Unlock()
		if _, err := os.Stat(scopePath); errors.Is(err, os.ErrNotExist) {
			s.indexDropScope(scopeDir)
		}
	}
	return true, pruned, firstErr
}

// readArchiveHeader opens path, stats the open file descriptor, and streams just the
// version and archived_at fields from an archive file without decoding the full session
// payload or snapshots. It stops as soon as top-level version and archived_at are read,
// and falls back to streaming session.archive.archived_at for existing v1 files that
// predate the top-level archived_at field.
func (s *FileArchiveStore) readArchiveHeader(path string) (os.FileInfo, int, time.Time, error) {
	// On Windows a scan handle can block rename or removal. Hold a read
	// lock for this one file, never for the whole prune pass.
	if runtime.GOOS == "windows" {
		s.mu.RLock()
		defer s.mu.RUnlock()
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, 0, time.Time{}, errNonRegularArchive
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		return nil, 0, time.Time{}, errNonRegularArchive
	}

	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		return nil, 0, time.Time{}, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, 0, time.Time{}, errors.New("host: archive root is not a JSON object")
	}

	var (
		version       int
		archivedAt    time.Time
		hasVersion    bool
		hasArchivedAt bool
	)

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, 0, time.Time{}, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, 0, time.Time{}, errors.New("host: expected string key in archive envelope")
		}

		switch key {
		case "version":
			if err := dec.Decode(&version); err != nil {
				return nil, 0, time.Time{}, err
			}
			hasVersion = true
			if version != ArchiveSchemaVersion {
				return info, version, time.Time{}, nil
			}
			if hasArchivedAt {
				return info, version, archivedAt, nil
			}
		case "archived_at":
			if err := dec.Decode(&archivedAt); err != nil {
				return nil, 0, time.Time{}, err
			}
			if !archivedAt.IsZero() {
				hasArchivedAt = true
				if hasVersion {
					return info, version, archivedAt, nil
				}
			}
		case "session":
			if hasArchivedAt {
				if err := skipJSONValue(dec); err != nil {
					return nil, 0, time.Time{}, err
				}
				continue
			}
			ts, found, stoppedEarly, err := readSessionArchivedAt(dec, hasVersion)
			if err != nil {
				return nil, 0, time.Time{}, err
			}
			if found {
				archivedAt = ts
				hasArchivedAt = true
			}
			if stoppedEarly {
				return info, version, archivedAt, nil
			}
		default:
			if err := skipJSONValue(dec); err != nil {
				return nil, 0, time.Time{}, err
			}
		}
	}

	return info, version, archivedAt, nil
}

func readSessionArchivedAt(dec *json.Decoder, stopOnFound bool) (archivedAt time.Time, found bool, stoppedEarly bool, err error) {
	tok, err := dec.Token()
	if err != nil {
		return time.Time{}, false, false, err
	}
	if tok == nil {
		return time.Time{}, false, false, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return time.Time{}, false, false, errors.New("host: archive session is not a JSON object")
	}

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return time.Time{}, false, false, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return time.Time{}, false, false, errors.New("host: expected string key in session object")
		}

		if key != "archive" {
			if err := skipJSONValue(dec); err != nil {
				return time.Time{}, false, false, err
			}
			continue
		}

		archTok, err := dec.Token()
		if err != nil {
			return time.Time{}, false, false, err
		}
		if archTok == nil {
			continue
		}
		if delim, ok := archTok.(json.Delim); !ok || delim != '{' {
			return time.Time{}, false, false, errors.New("host: session.archive is not a JSON object")
		}

		for dec.More() {
			archKeyTok, err := dec.Token()
			if err != nil {
				return time.Time{}, false, false, err
			}
			archKey, ok := archKeyTok.(string)
			if !ok {
				return time.Time{}, false, false, errors.New("host: expected string key in archive object")
			}

			if archKey == "archived_at" {
				var ts time.Time
				if err := dec.Decode(&ts); err != nil {
					return time.Time{}, false, false, err
				}
				if !ts.IsZero() {
					archivedAt = ts
					found = true
					if stopOnFound {
						return archivedAt, true, true, nil
					}
				}
				continue
			}

			if err := skipJSONValue(dec); err != nil {
				return time.Time{}, false, false, err
			}
		}
		// Consume closing '}' of archive object.
		if _, err := dec.Token(); err != nil {
			return time.Time{}, false, false, err
		}
	}

	// Consume closing '}' of session object.
	if _, err := dec.Token(); err != nil {
		return time.Time{}, false, false, err
	}
	return archivedAt, found, false, nil
}

func skipJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	if delim != '{' && delim != '[' {
		return fmt.Errorf("host: unexpected JSON delimiter %q", delim)
	}
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				depth++
			case '}', ']':
				depth--
			}
		}
	}
	return nil
}

func (s *FileArchiveStore) isExpired(archivedAt, now time.Time) bool {
	if s.retention <= 0 || archivedAt.IsZero() {
		return false
	}
	return now.Sub(archivedAt) >= s.retention
}

func (s *FileArchiveStore) pathsForKey(key SessionKey) (scopePath, filePath string) {
	scopePath = filepath.Join(s.dir, scopeDirName(key.Namespace))
	filePath = filepath.Join(scopePath, sessionFileName(key.Name))
	return scopePath, filePath
}

func scopeVersionFromNamespace(namespace string) int {
	ns := strings.TrimSpace(namespace)
	rest, ok := strings.CutPrefix(ns, "scope_v")
	if !ok {
		return 0
	}
	verStr, hexPart, ok := strings.Cut(rest, "_")
	if !ok || len(verStr) == 0 || len(hexPart) != 24 {
		return 0
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return 0
		}
	}
	ver, err := strconv.Atoi(verStr)
	if err != nil || ver <= 0 {
		return 0
	}
	return ver
}

func archiveBoundaryMatches(namespace string, boundaryVersion int) bool {
	want := scopeVersionFromNamespace(namespace)
	if want == 0 {
		return true
	}
	return boundaryVersion == want
}

func scopeDirName(namespace string) string {
	if scopeVersionFromNamespace(namespace) > 0 {
		sum := sha256.Sum256([]byte("sb:" + namespace))
		return "sb_" + hex.EncodeToString(sum[:])[:24]
	}
	sum := sha256.Sum256([]byte("ns:" + namespace))
	return "ns_" + hex.EncodeToString(sum[:])[:24]
}

func isArchiveScopeDir(name string) bool {
	if len(name) != 27 || (!strings.HasPrefix(name, "ns_") && !strings.HasPrefix(name, "sb_")) {
		return false
	}
	for _, c := range name[3:] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isArchiveFileName(name string) bool {
	if len(name) != 37 || !strings.HasSuffix(name, ".json") {
		return false
	}
	for i := 0; i < 32; i++ {
		c := name[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func sessionFileName(name string) string {
	sum := sha256.Sum256([]byte("name:" + name))
	return hex.EncodeToString(sum[:])[:32] + ".json"
}

func writeFileAtomic(dir, targetPath string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".archive-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpPath, archiveFilePerm)

	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func removeDirIfEmpty(dir string) {
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) == 0 {
		_ = os.Remove(dir)
	}
}
