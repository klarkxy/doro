//go:build !windows

package tui

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func readTTYPassword(ctx context.Context, f *os.File, pw io.Writer, prompt string) (string, error) {
	return readTTYPasswordWithBanner(ctx, f, pw, prompt, nil)
}

func readTTYPasswordWithBanner(ctx context.Context, f *os.File, pw io.Writer, prompt string, beforePrompt func() error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd := int(f.Fd())

	// Put the TTY into raw mode BEFORE writing the prompt or reading input so
	// ECHO is disabled atomically and this reader owns the sole term.Restore.
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	restored := false
	restoreTerm := func() {
		if !restored && oldState != nil {
			restored = true
			_ = term.Restore(fd, oldState)
		}
	}
	defer restoreTerm()

	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer rPipe.Close()

	var wakeOnce sync.Once
	wake := func() {
		wakeOnce.Do(func() {
			_ = wPipe.Close()
		})
	}
	defer wake()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	var signaled atomic.Bool
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-sigCh:
			signaled.Store(true)
			wake()
		case <-ctx.Done():
			wake()
		case <-stopWatch:
		}
	}()

	if beforePrompt != nil {
		if err := beforePrompt(); err != nil {
			close(stopWatch)
			<-watchDone
			return "", err
		}
		_, _ = io.WriteString(pw, "\r")
	}

	rawPrompt := strings.ReplaceAll(strings.ReplaceAll(prompt, "\r\n", "\n"), "\n", "\r\n")
	if _, err := io.WriteString(pw, rawPrompt); err != nil {
		close(stopWatch)
		<-watchDone
		return "", err
	}

	raw, readErr := readUnixRawSecretLoop(ctx, fd, int(rPipe.Fd()), &signaled)

	close(stopWatch)
	<-watchDone

	if readErr != nil {
		clear(raw)
		drainUnixTTYInput(fd)
		restoreTerm()
		_, _ = io.WriteString(pw, "\n")
		return "", readErr
	}

	secret := string(raw)
	clear(raw)
	restoreTerm()
	_, _ = io.WriteString(pw, "\n")
	return secret, nil
}

func readUnixRawSecretLoop(ctx context.Context, fd, wakeFD int, signaled *atomic.Bool) ([]byte, error) {
	var (
		raw []byte
		buf [1]byte
	)
	defer clear(buf[:])

	pollFDs := []unix.PollFd{
		{Fd: int32(fd), Events: unix.POLLIN},
		{Fd: int32(wakeFD), Events: unix.POLLIN},
	}

	for {
		if signaled.Load() {
			return raw, ErrInterrupted
		}
		if err := ctx.Err(); err != nil {
			return raw, err
		}

		pollFDs[0].Revents = 0
		pollFDs[1].Revents = 0
		nReady, err := unix.Poll(pollFDs, -1)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return raw, err
		}
		if signaled.Load() {
			return raw, ErrInterrupted
		}
		if err := ctx.Err(); err != nil {
			return raw, err
		}
		if pollFDs[1].Revents != 0 {
			if signaled.Load() {
				return raw, ErrInterrupted
			}
			if err := ctx.Err(); err != nil {
				return raw, err
			}
			return raw, ErrInterrupted
		}
		if nReady == 0 {
			continue
		}
		if pollFDs[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return raw, io.EOF
		}
		if pollFDs[0].Revents&unix.POLLIN == 0 {
			if pollFDs[0].Revents&unix.POLLHUP != 0 {
				return raw, io.EOF
			}
			continue
		}

		n, rErr := unix.Read(fd, buf[:])
		if rErr != nil {
			if errors.Is(rErr, syscall.EINTR) {
				continue
			}
			return raw, rErr
		}
		if n == 0 {
			return raw, io.EOF
		}

		b := buf[0]
		buf[0] = 0
		switch b {
		case '\r':
			consumeOptionalLF(fd)
			return raw, nil
		case '\n':
			return raw, nil
		case 0x03: // Ctrl+C
			return raw, ErrInterrupted
		case 0x04: // Ctrl+D
			if len(raw) == 0 {
				return raw, io.EOF
			}
			return raw, nil
		case 0x7f, 0x08: // DEL / Backspace
			raw = popLastUTF8RuneAndZero(raw)
		case 0x15: // Ctrl+U
			clear(raw)
			raw = raw[:0]
		default:
			if b >= 0x20 || b == '\t' {
				raw = append(raw, b)
			}
		}
	}
}

func consumeOptionalLF(fd int) {
	pollFDs := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	nReady, err := unix.Poll(pollFDs, 0)
	if err != nil || nReady <= 0 || pollFDs[0].Revents&unix.POLLIN == 0 {
		return
	}
	// Only consume an immediate trailing '\n' paired with '\r' when already buffered.
	var peek [1]byte
	if n, err := unix.Read(fd, peek[:]); err == nil && n == 1 && peek[0] != '\n' {
		// Cannot push back into kernel TTY buffer; ignore non-LF.
	}
	clear(peek[:])
}

func drainUnixTTYInput(fd int) {
	pollFDs := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var scratch [256]byte
	defer clear(scratch[:])
	for range 16 {
		pollFDs[0].Revents = 0
		nReady, err := unix.Poll(pollFDs, 0)
		if err != nil || nReady <= 0 || pollFDs[0].Revents&unix.POLLIN == 0 {
			return
		}
		n, rErr := unix.Read(fd, scratch[:])
		clear(scratch[:])
		if rErr != nil || n <= 0 {
			return
		}
	}
}

func popLastUTF8RuneAndZero(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	_, size := utf8.DecodeLastRune(b)
	if size <= 0 || size > len(b) {
		size = 1
	}
	clear(b[len(b)-size:])
	return b[:len(b)-size]
}
