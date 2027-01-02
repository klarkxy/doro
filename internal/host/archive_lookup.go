package host

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type diskArchiveLookupEnvelope struct {
	Version         int                      `json:"version"`
	BoundaryVersion int                      `json:"boundary_version"`
	ArchivedAt      time.Time                `json:"archived_at"`
	Session         diskArchiveLookupSession `json:"session"`
}

type diskArchiveLookupSession struct {
	SessionID string                   `json:"session_id"`
	Key       SessionKey               `json:"key"`
	Archive   diskArchiveLookupArchive `json:"archive"`
}

type diskArchiveLookupArchive struct {
	ArchivedAt time.Time `json:"archived_at"`
}

type lookupCandidate struct {
	fullPath   string
	size       int64
	modTime    time.Time
	key        SessionKey
	archivedAt time.Time
}

// LookupSessionID resolves just one ID without building a List of every
// archived history and snapshot in the workspace. Save publishes complete
// files atomically. Never hold the store lock for a whole scan or decode.
func (s *FileArchiveStore) LookupSessionID(ctx context.Context, namespace, id string) (SessionKey, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return SessionKey{}, false, err
	}
	if s.disabled || id == "" {
		return SessionKey{}, false, nil
	}
	ns := strings.TrimSpace(namespace)
	scopeDir, dir := s.resolveScopePath(ns)

	dirInfo, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		s.indexDropScope(scopeDir)
		return SessionKey{}, false, nil
	}
	if err != nil {
		return SessionKey{}, false, err
	}

	wallNow := time.Now()
	now := s.clock()

	// Fast path: validate scope directory mtime against our in-memory metadata index.
	if key, found, handled := s.tryLookupFromIndex(dir, ns, scopeDir, id, dirInfo.ModTime(), wallNow, now); handled {
		return key, found, nil
	}

	// Slow path: synchronize scope index incrementally, reading only new/changed/racy files.
	return s.syncAndLookupSessionID(ctx, ns, scopeDir, dir, dirInfo.ModTime(), id, wallNow, now)
}

func (s *FileArchiveStore) tryLookupFromIndex(dir, ns, scopeDir, id string, dirModTime, wallNow, now time.Time) (SessionKey, bool, bool) {
	if isRacyModTime(dirModTime, wallNow) {
		return SessionKey{}, false, false
	}

	s.indexMu.RLock()
	sc := s.idx.scopes[scopeDir]
	if sc == nil || !sc.complete || sc.headerOnlyCount > 0 || !sc.dirModTime.Equal(dirModTime) || sc.isAnyFileRacy(wallNow) {
		s.indexMu.RUnlock()
		return SessionKey{}, false, false
	}
	names := sc.bySessionID[id]
	if len(names) == 0 {
		s.indexMu.RUnlock()
		return SessionKey{}, false, true
	}
	// Copy candidate stats under RLock, then validate on disk without holding indexMu.
	var small [2]lookupCandidate
	cands := small[:0]
	if len(names) > len(small) {
		cands = make([]lookupCandidate, 0, len(names))
	}
	for _, fn := range names {
		if m := sc.files[fn]; m != nil {
			if m.key.Namespace != ns || !archiveBoundaryMatches(ns, m.boundaryVersion) {
				continue
			}
			fp := m.fullPath
			if fp == "" {
				fp = filepath.Join(dir, fn)
			}
			cands = append(cands, lookupCandidate{
				fullPath:   fp,
				size:       m.size,
				modTime:    m.modTime,
				key:        m.key,
				archivedAt: m.archivedAt,
			})
		}
	}
	s.indexMu.RUnlock()

	for _, c := range cands {
		linfo, err := os.Lstat(c.fullPath)
		if err != nil || !linfo.Mode().IsRegular() ||
			linfo.Size() != c.size || !linfo.ModTime().Equal(c.modTime) ||
			isRacyModTime(linfo.ModTime(), wallNow) {
			// File was modified/removed/replaced externally; refresh scope from disk.
			return SessionKey{}, false, false
		}
		if !s.isExpired(c.archivedAt, now) {
			return c.key, true, true
		}
	}
	return SessionKey{}, false, true
}

func (s *FileArchiveStore) syncAndLookupSessionID(ctx context.Context, ns, scopeDir, dir string, dirModTime time.Time, id string, wallNow, now time.Time) (SessionKey, bool, error) {
	startGen := s.currentIndexGen()
	files, err := s.readScopeEntries(dir)
	if errors.Is(err, fs.ErrNotExist) {
		s.indexDropScope(scopeDir)
		return SessionKey{}, false, nil
	}
	if err != nil {
		return SessionKey{}, false, err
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
	var match SessionKey

	for _, entry := range files {
		if err := ctx.Err(); err != nil {
			return SessionKey{}, false, err
		}
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		info, iErr := entry.Info()
		if iErr != nil {
			complete = false
			continue
		}
		if !isArchiveFileName(name) {
			// Non-archive .json file: preserve existing header meta for Prune if unchanged.
			if prev := oldFiles[name]; prev != nil && prev.size == info.Size() && prev.modTime.Equal(info.ModTime()) && !isRacyModTime(info.ModTime(), wallNow) {
				newFiles[name] = prev
			} else {
				complete = false
			}
			continue
		}

		if prev := oldFiles[name]; prev != nil && !prev.headerOnly &&
			prev.size == info.Size() && prev.modTime.Equal(info.ModTime()) &&
			!isRacyModTime(info.ModTime(), wallNow) {
			newFiles[name] = prev
			if prev.valid && prev.sessionID == id && !s.isExpired(prev.archivedAt, now) {
				if match.Name == "" || prev.key.Name < match.Name {
					match = prev.key
				}
			}
			continue
		}

		fullPath := filepath.Join(dir, name)
		raw, fileInfo, err := s.readArchiveFile(ctx, fullPath)
		if err != nil {
			if ctx.Err() != nil {
				return SessionKey{}, false, ctx.Err()
			}
			if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errNonRegularArchive) {
				complete = false
			}
			continue
		}
		meta := decodeArchiveLookupMeta(ns, name, fullPath, raw, fileInfo)
		newFiles[name] = meta
		if meta.valid && meta.sessionID == id && !s.isExpired(meta.archivedAt, now) {
			if match.Name == "" || meta.key.Name < match.Name {
				match = meta.key
			}
		}
	}

	if complete {
		if postInfo, pErr := os.Stat(dir); pErr == nil && postInfo.ModTime().Equal(dirModTime) {
			s.indexStoreScope(scopeDir, dirModTime, newFiles, true, startGen)
		}
	}
	return match, match.Name != "", nil
}

func decodeArchiveLookupMeta(ns, fileName, fullPath string, raw []byte, info os.FileInfo) *archiveFileMeta {
	meta := &archiveFileMeta{
		fullPath: fullPath,
		size:     info.Size(),
		modTime:  info.ModTime(),
	}
	var env diskArchiveLookupEnvelope
	if json.Unmarshal(raw, &env) != nil {
		return meta
	}
	meta.version = env.Version
	meta.boundaryVersion = env.BoundaryVersion
	meta.archivedAt = env.Session.Archive.ArchivedAt
	if !env.ArchivedAt.IsZero() {
		meta.pruneArchivedAt = env.ArchivedAt
	} else {
		meta.pruneArchivedAt = env.Session.Archive.ArchivedAt
	}
	if env.Version != ArchiveSchemaVersion || !archiveBoundaryMatches(ns, env.BoundaryVersion) {
		return meta
	}
	key := env.Session.Key.Normalize()
	if key.Namespace != ns || key.Validate() != nil || sessionFileName(key.Name) != fileName {
		return meta
	}
	meta.valid = true
	meta.sessionID = env.Session.SessionID
	meta.key = key
	return meta
}
