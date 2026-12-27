//go:build !windows

package timings

import "time"

const clockName = "time.Now (monotonic)"

func now() time.Time { return time.Now() }
