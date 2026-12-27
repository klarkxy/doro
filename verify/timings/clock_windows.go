package timings

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// As in Go's testing benchmarks, use QPC on Windows. time.Now can round
// even an entire warm MCP exchange to zero on this platform.
const clockName = "QueryPerformanceCounter"

var (
	kernel    = windows.NewLazySystemDLL("kernel32.dll")
	counter   = kernel.NewProc("QueryPerformanceCounter")
	frequency = query(kernel.NewProc("QueryPerformanceFrequency"))
)

func query(proc *windows.LazyProc) int64 {
	var n int64
	if ok, _, err := proc.Call(uintptr(unsafe.Pointer(&n))); ok == 0 {
		panic(err)
	}
	return n
}

type tick int64

func now() tick { return tick(query(counter)) }
func (t tick) Sub(start tick) time.Duration {
	return time.Duration(float64(t-start) * float64(time.Second) / float64(frequency))
}
