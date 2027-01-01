//go:build linux || openbsd

package filediff

import (
	"os"
	"syscall"
	"time"
)

func statChangeTime(_ string, fi os.FileInfo) (time.Time, bool) {
	if fi == nil {
		return time.Time{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return time.Time{}, false
	}
	if st.Ctim.Sec <= 0 && st.Ctim.Nsec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec)), true
}
