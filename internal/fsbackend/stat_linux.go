//go:build linux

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
		atime = time.Unix(int64(st.Atim.Sec), int64(st.Atim.Nsec)).UTC()
		mtime = time.Unix(int64(st.Mtim.Sec), int64(st.Mtim.Nsec)).UTC()
		ctime = time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec)).UTC()
		birthtime = ctime
	}
	return atime, mtime, ctime, birthtime
}
