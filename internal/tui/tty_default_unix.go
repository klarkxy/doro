//go:build !windows

package tui

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const defaultTTYDevicePath = "/dev/tty"

func enableDefaultTTYVirtualTerminal(_ int) (func(), error) {
	return func() {}, nil
}

func watchDefaultTTYResize(onResize func(int, int)) (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, unix.SIGWINCH)

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				signal.Stop(ch)
				return
			case <-ch:
				if w, h, err := term.GetSize(int(os.Stderr.Fd())); err == nil {
					onResize(w, h)
				}
			}
		}
	}()

	return func() {
		cancel()
		wg.Wait()
	}, nil
}

func readDefaultTTYChunk(devTty *os.File, timeout time.Duration) ([]byte, bool, error) {
	fd := int(devTty.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = term.Restore(fd, oldState) }()

	if timeout > 0 {
		deadline := time.Now().Add(timeout)
		pollFDs := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			rem := time.Until(deadline)
			if rem <= 0 {
				return nil, false, nil
			}
			ms := int(rem.Milliseconds())
			if ms < 1 {
				ms = 1
			}
			pollFDs[0].Revents = 0
			nReady, pErr := unix.Poll(pollFDs, ms)
			if pErr != nil {
				if errors.Is(pErr, syscall.EINTR) {
					continue
				}
				return nil, false, pErr
			}
			if nReady == 0 {
				return nil, false, nil
			}
			if pollFDs[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
				return nil, false, nil
			}
			if pollFDs[0].Revents&unix.POLLIN != 0 {
				break
			}
			if pollFDs[0].Revents&unix.POLLHUP != 0 {
				return nil, false, nil
			}
		}
	}

	var buffer [1024]byte
	n, err := devTty.Read(buffer[:])
	if err != nil {
		return nil, false, err
	}
	out := make([]byte, n)
	copy(out, buffer[:n])
	return out, n > 0, nil
}
