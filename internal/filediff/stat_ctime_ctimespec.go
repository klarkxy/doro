//go:build darwin || freebsd || netbsd || dragonfly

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
	if st.Ctimespec.Sec <= 0 && st.Ctimespec.Nsec <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec)), true
}
