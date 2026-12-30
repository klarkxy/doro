//go:build windows

package fsbackend

import (
	"io/fs"
	"syscall"
	"time"
)

func extractFileTimes(info fs.FileInfo) (atime, mtime, ctime, birthtime time.Time) {
	mt := info.ModTime().UTC()
	atime, mtime, ctime, birthtime = mt, mt, mt, mt
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok && data != nil {
		if ns := data.LastAccessTime.Nanoseconds(); ns > 0 {
			atime = time.Unix(0, ns).UTC()
		}
		if ns := data.LastWriteTime.Nanoseconds(); ns > 0 {
			mtime = time.Unix(0, ns).UTC()
			ctime = mtime
		}
		if ns := data.CreationTime.Nanoseconds(); ns > 0 {
			birthtime = time.Unix(0, ns).UTC()
		}
	}
	return atime, mtime, ctime, birthtime
}
