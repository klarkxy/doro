//go:build !windows && !linux && !darwin

package fsbackend

import (
	"io/fs"
	"time"
)

func extractFileTimes(info fs.FileInfo) (atime, mtime, ctime, birthtime time.Time) {
	mt := info.ModTime().UTC()
	return mt, mt, mt, mt
}
