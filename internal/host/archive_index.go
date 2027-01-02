package host

import (
	"cmp"
	"encoding/json"
	"os"
	"slices"
	"time"
)

const (
	// archiveRacyWindow guards against coarse filesystem mtime resolution
	// (Windows NTFS timer tick ~15.6ms; Unix high-res ~1-10ms). Files or
	// directories modified within this window of wall-clock now are re-verified
	// from disk so same-tick external modifications are never missed.
	archiveRacyWindow = 50 * time.Millisecond

	// maxCachedSessionEntries and maxCachedSessionBytes bound the optional
	// parsed PersistedSession cache used by List/ListAll.
	maxCachedSessionEntries = 16
	maxCachedSessionBytes   = 16 << 20 // 16 MiB
)

type archiveFileMeta struct {
	fullPath        string
	size            int64
	modTime         time.Time
	headerOnly      bool // true when populated only by readArchiveHeader (PruneExpired)
	valid           bool // valid v1 envelope matching boundary & filename (when !headerOnly)
	version         int
	boundaryVersion int
	sessionID       string
	key             SessionKey
	archivedAt      time.Time // session.archive.archived_at (used by LookupSessionID/List)
	pruneArchivedAt time.Time // top-level archived_at fallback session.archive.archived_at (used by Prune)
}

type scopeIndex struct {
	dirModTime       time.Time
	complete         bool
	files            map[string]*archiveFileMeta
	bySessionID      map[string][]string // sessionID -> filenames sorted by key.Name
	headerOnlyCount  int
	minPruneArchived time.Time
	maxFileModTime   time.Time
	maxWholeSecMod   time.Time
	hasWholeSecMod   bool
}

type rootIndex struct {
	dirModTime time.Time
	complete   bool
	scopeDirs  []string
}

type sessionCacheKey struct {
	scopeDir string
	fileName string
}

type cachedSessionEntry struct {
	size            int64
	modTime         time.Time
	boundaryVersion int
	pruneArchivedAt time.Time
	session         PersistedSession
	lastUsed        uint64
}

type cachedScopePath struct {
	scopeDir  string
	scopePath string
}

type archiveIndex struct {
	gen              uint64
	root             rootIndex
	scopes           map[string]*scopeIndex
	scopePaths       map[string]cachedScopePath
	sessionCache     map[sessionCacheKey]*cachedSessionEntry
	sessionCacheSize int64
	sessionCacheTick uint64
}

func (s *FileArchiveStore) resolveScopePath(ns string) (scopeDir, scopePath string) {
	s.indexMu.RLock()
	if cp, ok := s.idx.scopePaths[ns]; ok {
		s.indexMu.RUnlock()
		return cp.scopeDir, cp.scopePath
	}
	s.indexMu.RUnlock()

	scopeDir = scopeDirName(ns)
	scopePath = s.dir + string(os.PathSeparator) + scopeDir
	s.indexMu.Lock()
	if s.idx.scopePaths == nil {
		s.idx.scopePaths = make(map[string]cachedScopePath, 4)
	}
	if len(s.idx.scopePaths) < 64 {
		s.idx.scopePaths[ns] = cachedScopePath{scopeDir: scopeDir, scopePath: scopePath}
	}
	s.indexMu.Unlock()
	return scopeDir, scopePath
}

func (s *FileArchiveStore) needsRootStatOnSave(scopeDir string) bool {
	s.indexMu.RLock()
	need := s.idx.root.complete
	if need {
		_, found := slices.BinarySearch(s.idx.root.scopeDirs, scopeDir)
		need = !found
	}
	s.indexMu.RUnlock()
	return need
}

func isRacyModTime(modTime, wallNow time.Time) bool {
	if modTime.IsZero() {
		return true
	}
	diff := wallNow.Sub(modTime)
	if diff < 0 {
		diff = -diff
	}
	if modTime.Nanosecond() == 0 {
		return diff < 2*time.Second
	}
	return diff < archiveRacyWindow
}

func (sc *scopeIndex) isAnyFileRacy(wallNow time.Time) bool {
	if sc == nil || len(sc.files) == 0 {
		return false
	}
	if !sc.maxFileModTime.IsZero() && isRacyModTime(sc.maxFileModTime, wallNow) {
		return true
	}
	if sc.hasWholeSecMod && isRacyModTime(sc.maxWholeSecMod, wallNow) {
		return true
	}
	return false
}

func (sc *scopeIndex) rebuildDerived() {
	sc.bySessionID = make(map[string][]string, len(sc.files))
	sc.headerOnlyCount = 0
	sc.minPruneArchived = time.Time{}
	sc.maxFileModTime = time.Time{}
	sc.maxWholeSecMod = time.Time{}
	sc.hasWholeSecMod = false

	for fileName, m := range sc.files {
		if m.headerOnly {
			sc.headerOnlyCount++
		}
		if !m.modTime.IsZero() {
			if m.modTime.Nanosecond() == 0 {
				if !sc.hasWholeSecMod || m.modTime.After(sc.maxWholeSecMod) {
					sc.maxWholeSecMod = m.modTime
					sc.hasWholeSecMod = true
				}
			} else if sc.maxFileModTime.IsZero() || m.modTime.After(sc.maxFileModTime) {
				sc.maxFileModTime = m.modTime
			}
		}
		if m.version == ArchiveSchemaVersion && !m.pruneArchivedAt.IsZero() {
			if sc.minPruneArchived.IsZero() || m.pruneArchivedAt.Before(sc.minPruneArchived) {
				sc.minPruneArchived = m.pruneArchivedAt
			}
		}
		if !m.headerOnly && m.valid && m.sessionID != "" && isArchiveFileName(fileName) {
			sc.bySessionID[m.sessionID] = append(sc.bySessionID[m.sessionID], fileName)
		}
	}
	for id, names := range sc.bySessionID {
		if len(names) > 1 {
			slices.SortFunc(names, func(a, b string) int {
				return cmp.Compare(sc.files[a].key.Name, sc.files[b].key.Name)
			})
			sc.bySessionID[id] = names
		}
	}
}

func (sc *scopeIndex) recordFileModTime(modTime time.Time) {
	if modTime.IsZero() {
		return
	}
	if modTime.Nanosecond() == 0 {
		if !sc.hasWholeSecMod || modTime.After(sc.maxWholeSecMod) {
			sc.maxWholeSecMod = modTime
			sc.hasWholeSecMod = true
		}
	} else if sc.maxFileModTime.IsZero() || modTime.After(sc.maxFileModTime) {
		sc.maxFileModTime = modTime
	}
}

func (s *FileArchiveStore) currentIndexGen() uint64 {
	s.indexMu.RLock()
	g := s.idx.gen
	s.indexMu.RUnlock()
	return g
}

func (s *FileArchiveStore) indexDropAll() {
	s.indexMu.Lock()
	s.idx.gen++
	s.idx.root = rootIndex{}
	s.idx.scopes = nil
	s.idx.sessionCache = nil
	s.idx.sessionCacheSize = 0
	s.indexMu.Unlock()
}

func (s *FileArchiveStore) indexDropScope(scopeDir string) {
	s.indexMu.Lock()
	s.idx.gen++
	if s.idx.scopes != nil {
		delete(s.idx.scopes, scopeDir)
	}
	if s.idx.root.complete {
		if pos, ok := slices.BinarySearch(s.idx.root.scopeDirs, scopeDir); ok {
			s.idx.root.scopeDirs = slices.Delete(s.idx.root.scopeDirs, pos, pos+1)
			s.idx.root.complete = false
		}
	}
	s.evictScopeSessionCacheLocked(scopeDir)
	s.indexMu.Unlock()
}

func (s *FileArchiveStore) indexRecordSave(
	scopeDir, fileName, fullPath string,
	env diskArchiveEnvelope,
	expectedSize int64,
	fileInfo os.FileInfo, fErr error,
	preDirInfo os.FileInfo, preDirErr error,
	dirInfo os.FileInfo, dErr error,
	preRootInfo os.FileInfo, preRootErr error,
	rootInfo os.FileInfo, rErr error,
) {
	wallNow := time.Now()
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	s.idx.gen++
	s.evictSessionCacheKeyLocked(sessionCacheKey{scopeDir: scopeDir, fileName: fileName})

	// Guard against a concurrent cross-process overwrite between rename and Lstat.
	if fErr != nil || fileInfo == nil || !fileInfo.Mode().IsRegular() || fileInfo.Size() != expectedSize {
		if sc := s.idx.scopes[scopeDir]; sc != nil {
			sc.complete = false
			delete(sc.files, fileName)
		}
		if s.idx.root.complete {
			s.idx.root.complete = false
		}
		return
	}

	if s.idx.scopes == nil {
		s.idx.scopes = make(map[string]*scopeIndex)
	}
	sc := s.idx.scopes[scopeDir]
	if sc == nil {
		sc = &scopeIndex{files: make(map[string]*archiveFileMeta)}
		s.idx.scopes[scopeDir] = sc
	}
	pruneAt := env.ArchivedAt
	if pruneAt.IsZero() {
		pruneAt = env.Session.Archive.ArchivedAt
	}
	prev := sc.files[fileName]
	meta := &archiveFileMeta{
		fullPath:        fullPath,
		size:            fileInfo.Size(),
		modTime:         fileInfo.ModTime(),
		headerOnly:      false,
		valid:           true,
		version:         ArchiveSchemaVersion,
		boundaryVersion: env.BoundaryVersion,
		sessionID:       env.Session.SessionID,
		key:             env.Session.Key,
		archivedAt:      env.Session.Archive.ArchivedAt,
		pruneArchivedAt: pruneAt,
	}
	sc.files[fileName] = meta

	if sc.complete {
		// Only stamp the new dirModTime if the directory had not already diverged
		// (and was not in the racy mtime window) prior to our Save; otherwise mark
		// incomplete so externally dropped files are never masked.
		if dErr == nil && dirInfo != nil &&
			preDirErr == nil && preDirInfo != nil &&
			sc.dirModTime.Equal(preDirInfo.ModTime()) &&
			!isRacyModTime(preDirInfo.ModTime(), wallNow) {
			sc.dirModTime = dirInfo.ModTime()
		} else {
			sc.complete = false
		}
		// Fast incremental update when replacing/inserting without invalidating minPruneArchived.
		if sc.complete {
			if prev == nil && !sc.hasWholeSecMod && meta.modTime.Nanosecond() != 0 {
				sc.recordFileModTime(meta.modTime)
				if !meta.pruneArchivedAt.IsZero() && (sc.minPruneArchived.IsZero() || meta.pruneArchivedAt.Before(sc.minPruneArchived)) {
					sc.minPruneArchived = meta.pruneArchivedAt
				}
				if meta.sessionID != "" && isArchiveFileName(fileName) {
					if sc.bySessionID == nil {
						sc.bySessionID = make(map[string][]string)
					}
					names := append(sc.bySessionID[meta.sessionID], fileName)
					if len(names) > 1 {
						slices.SortFunc(names, func(a, b string) int {
							return cmp.Compare(sc.files[a].key.Name, sc.files[b].key.Name)
						})
					}
					sc.bySessionID[meta.sessionID] = names
				}
			} else {
				sc.rebuildDerived()
			}
		}
	}

	if s.idx.root.complete {
		if pos, ok := slices.BinarySearch(s.idx.root.scopeDirs, scopeDir); !ok {
			if rErr == nil && rootInfo != nil &&
				preRootErr == nil && preRootInfo != nil &&
				s.idx.root.dirModTime.Equal(preRootInfo.ModTime()) &&
				!isRacyModTime(preRootInfo.ModTime(), wallNow) {
				s.idx.root.scopeDirs = slices.Insert(s.idx.root.scopeDirs, pos, scopeDir)
				s.idx.root.dirModTime = rootInfo.ModTime()
			} else {
				s.idx.root.complete = false
			}
		}
	}
}

func (s *FileArchiveStore) indexRecordDelete(
	scopeDir, fileName string,
	preDirInfo os.FileInfo, preDirErr error,
	dirInfo os.FileInfo, dErr error,
	preRootInfo os.FileInfo, preRootErr error,
	rootInfo os.FileInfo, rErr error,
) {
	wallNow := time.Now()
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	s.idx.gen++
	s.evictSessionCacheKeyLocked(sessionCacheKey{scopeDir: scopeDir, fileName: fileName})

	if dErr != nil || dirInfo == nil {
		if s.idx.scopes != nil {
			delete(s.idx.scopes, scopeDir)
		}
		if s.idx.root.complete {
			if rErr == nil && rootInfo != nil &&
				preRootErr == nil && preRootInfo != nil &&
				s.idx.root.dirModTime.Equal(preRootInfo.ModTime()) &&
				!isRacyModTime(preRootInfo.ModTime(), wallNow) {
				if pos, ok := slices.BinarySearch(s.idx.root.scopeDirs, scopeDir); ok {
					s.idx.root.scopeDirs = slices.Delete(s.idx.root.scopeDirs, pos, pos+1)
				}
				s.idx.root.dirModTime = rootInfo.ModTime()
			} else {
				s.idx.root.complete = false
			}
		}
		return
	}

	sc := s.idx.scopes[scopeDir]
	if sc == nil {
		return
	}
	delete(sc.files, fileName)
	if sc.complete {
		if preDirErr == nil && preDirInfo != nil &&
			sc.dirModTime.Equal(preDirInfo.ModTime()) &&
			!isRacyModTime(preDirInfo.ModTime(), wallNow) {
			sc.dirModTime = dirInfo.ModTime()
			sc.rebuildDerived()
		} else {
			sc.complete = false
		}
	}
}

func (s *FileArchiveStore) indexStoreScope(scopeDir string, dirModTime time.Time, files map[string]*archiveFileMeta, complete bool, startGen uint64) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	if s.idx.gen != startGen {
		return
	}
	if s.idx.scopes == nil {
		s.idx.scopes = make(map[string]*scopeIndex)
	}
	sc := &scopeIndex{
		dirModTime: dirModTime,
		complete:   complete,
		files:      files,
	}
	sc.rebuildDerived()
	s.idx.scopes[scopeDir] = sc
}

func (s *FileArchiveStore) indexStoreRoot(dirModTime time.Time, scopeDirs []string, startGen uint64) {
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	if s.idx.gen != startGen {
		return
	}
	slices.Sort(scopeDirs)
	s.idx.root = rootIndex{
		dirModTime: dirModTime,
		complete:   true,
		scopeDirs:  scopeDirs,
	}
	if len(s.idx.scopes) > 0 {
		present := make(map[string]struct{}, len(scopeDirs))
		for _, sd := range scopeDirs {
			present[sd] = struct{}{}
		}
		for sd := range s.idx.scopes {
			if _, ok := present[sd]; !ok {
				delete(s.idx.scopes, sd)
				s.evictScopeSessionCacheLocked(sd)
			}
		}
	}
}

func (s *FileArchiveStore) getCachedSession(scopeDir, fileName string, size int64, modTime time.Time) (*cachedSessionEntry, bool) {
	s.indexMu.RLock()
	e := s.idx.sessionCache[sessionCacheKey{scopeDir: scopeDir, fileName: fileName}]
	if e != nil && e.size == size && e.modTime.Equal(modTime) {
		// Copy struct header and deep-clone session outside? We clone before releasing
		// only if cheap; here copy entry pointer safely because cached entries are immutable once stored.
		s.indexMu.RUnlock()
		return e, true
	}
	s.indexMu.RUnlock()
	return nil, false
}

func (s *FileArchiveStore) putCachedSession(scopeDir, fileName string, size int64, modTime time.Time, boundaryVersion int, pruneArchivedAt time.Time, session PersistedSession, startGen uint64) {
	if size <= 0 || size > maxCachedSessionBytes/2 {
		return
	}
	cp := clonePersistedSession(session)
	s.indexMu.Lock()
	defer s.indexMu.Unlock()
	if s.idx.gen != startGen {
		return
	}
	if s.idx.sessionCache == nil {
		s.idx.sessionCache = make(map[sessionCacheKey]*cachedSessionEntry)
	}
	k := sessionCacheKey{scopeDir: scopeDir, fileName: fileName}
	s.evictSessionCacheKeyLocked(k)
	for len(s.idx.sessionCache) >= maxCachedSessionEntries || s.idx.sessionCacheSize+size > maxCachedSessionBytes {
		if !s.evictOldestSessionCacheLocked() {
			break
		}
	}
	s.idx.sessionCacheTick++
	s.idx.sessionCache[k] = &cachedSessionEntry{
		size:            size,
		modTime:         modTime,
		boundaryVersion: boundaryVersion,
		pruneArchivedAt: pruneArchivedAt,
		session:         cp,
		lastUsed:        s.idx.sessionCacheTick,
	}
	s.idx.sessionCacheSize += size
}

func (s *FileArchiveStore) evictSessionCacheKeyLocked(k sessionCacheKey) {
	if e, ok := s.idx.sessionCache[k]; ok {
		s.idx.sessionCacheSize -= e.size
		delete(s.idx.sessionCache, k)
	}
}

func (s *FileArchiveStore) evictScopeSessionCacheLocked(scopeDir string) {
	for k, e := range s.idx.sessionCache {
		if k.scopeDir == scopeDir {
			s.idx.sessionCacheSize -= e.size
			delete(s.idx.sessionCache, k)
		}
	}
}

func (s *FileArchiveStore) evictOldestSessionCacheLocked() bool {
	var oldestKey sessionCacheKey
	var oldestTick uint64
	found := false
	for k, e := range s.idx.sessionCache {
		if !found || e.lastUsed < oldestTick {
			oldestKey = k
			oldestTick = e.lastUsed
			found = true
		}
	}
	if !found {
		return false
	}
	s.evictSessionCacheKeyLocked(oldestKey)
	return true
}

func cloneAnyMapExact(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = cloneAnyExact(v)
	}
	return out
}

func cloneAnyExact(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneAnyMapExact(val)
	case map[string]string:
		if val == nil {
			return nil
		}
		out := make(map[string]string, len(val))
		for k, s := range val {
			out[k] = s
		}
		return out
	case []any:
		if val == nil {
			return nil
		}
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = cloneAnyExact(elem)
		}
		return out
	case []string:
		if val == nil {
			return nil
		}
		return append([]string{}, val...)
	default:
		return v
	}
}

func clonePersistedSession(in PersistedSession) PersistedSession {
	cp := in
	if in.Env != nil {
		cp.Env = make(map[string]string, len(in.Env))
		for k, v := range in.Env {
			cp.Env[k] = v
		}
	}
	if in.UnsetEnv != nil {
		cp.UnsetEnv = append([]string{}, in.UnsetEnv...)
	}
	if in.History != nil {
		cp.History = append([]TurnRecord{}, in.History...)
	}
	cp.Archive = *cloneArchiveRecord(&in.Archive)
	if in.Archive.Bindings != nil && len(in.Archive.Bindings) == 0 {
		cp.Archive.Bindings = []BindingSummary{}
	}
	if in.Archive.FilteredEnvKeys != nil && len(in.Archive.FilteredEnvKeys) == 0 {
		cp.Archive.FilteredEnvKeys = []string{}
	}
	if in.Archive.Snapshots != nil && len(in.Archive.Snapshots) == 0 {
		cp.Archive.Snapshots = map[string]json.RawMessage{}
	}
	cp.Archive.Extra = cloneAnyMapExact(in.Archive.Extra)
	if in.TouchedFiles != nil {
		cp.TouchedFiles = append([]PersistedFileState{}, in.TouchedFiles...)
	}
	return cp
}
