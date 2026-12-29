//go:build !windows

package filediff

import "os"

func isIgnorableChmodErr(_ error) bool {
	return false
}

func replaceFileAtomic(tmpPath, dstPath string) error {
	return os.Rename(tmpPath, dstPath)
}
