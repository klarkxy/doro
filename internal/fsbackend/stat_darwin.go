//go:build darwin

package fsbackend

import (
	"io/fs"
	"syscall"
	"time"
)

func extractFileTimes(info fs.FileInfo) (atime, mtime, ctime, birthtime time.Time) {
	mt := info.ModTime().UTC()
	atime, mtime, ctime, birthtime = mt, mt, mt, mt
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		atime = time.Unix(int64(st.Atimespec.Sec), int64(st.Atimespec.Nsec)).UTC()
		mtime = time.Unix(int64(st.Mtimespec.Sec), int64(st.Mtimespec.Nsec)).UTC()
		ctime = time.Unix(int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec)).UTC()
		birthtime = time.Unix(int64(st.Birthtimespec.Sec), int64(st.Birthtimespec.Nsec)).UTC()
	}
	return atime, mtime, ctime, birthtime
}
