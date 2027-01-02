//go:build !linux && !openbsd && !darwin && !freebsd && !netbsd && !dragonfly && !windows

package filediff

import (
	"os"
	"time"
)

func statChangeTime(_ string, _ os.FileInfo) (time.Time, bool) {
	return time.Time{}, false
}
