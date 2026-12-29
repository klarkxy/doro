package host

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ArchiveScopeDir returns the directory used by FileArchiveStore for a
// namespace without opening or creating an archive or reading user sessions.
func ArchiveScopeDir(root, namespace string) string {
	return filepath.Join(root, scopeDirName(namespace))
}

// CountScopeArchives counts non-expired, schema-valid archives in namespace
// strictly read-only without creating directories or deleting expired files.
// Returns (count, dirExists, err).
func CountScopeArchives(root, namespace string, retention time.Duration, now time.Time) (int, bool, error) {
	ns := strings.TrimSpace(namespace)
	scopePath := ArchiveScopeDir(root, ns)
	entries, err := os.ReadDir(scopePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, true, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fullPath := filepath.Join(scopePath, entry.Name())
		info, err := os.Lstat(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, true, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return 0, true, err
		}
		var env diskArchiveEnvelope
		if json.Unmarshal(raw, &env) != nil || env.Version != ArchiveSchemaVersion {
			continue
		}
		key := env.Session.Key.Normalize()
		if key.Namespace != ns || key.Validate() != nil || sessionFileName(key.Name) != entry.Name() {
			continue
		}
		if retention > 0 && !env.Session.Archive.ArchivedAt.IsZero() && now.Sub(env.Session.Archive.ArchivedAt) >= retention {
			continue
		}
		count++
	}
	return count, true, nil
}
