package host

import "path/filepath"

// ArchiveScopeDir returns the directory used by FileArchiveStore for a
// namespace without opening or creating an archive or reading user sessions.
func ArchiveScopeDir(root, namespace string) string {
	return filepath.Join(root, scopeDirName(namespace))
}
