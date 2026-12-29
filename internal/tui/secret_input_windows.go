//go:build windows

package tui

import (
	"context"
	"io"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	secretKernel32           = windows.NewLazySystemDLL("kernel32.dll")
	procReadConsoleInputW    = secretKernel32.NewProc("ReadConsoleInputW")
	procPeekConsoleInputW    = secretKernel32.NewProc("PeekConsoleInputW")
	procFlushConsoleInputBuf = secretKernel32.NewProc("FlushConsoleInputBuffer")
)

const (
	winConsoleKeyEvent = 0x0001
	winLeftCtrlMask    = 0x0008
	winRightCtrlMask   = 0x0004
	winCtrlMask        = winLeftCtrlMask | winRightCtrlMask
)

type winConsoleInputRecord struct {
	EventType uint16
	_         uint16
	Event     [16]byte
}

type winConsoleKeyEventRecord struct {
	KeyDown         int32
	RepeatCount     uint16
	VirtualKeyCode  uint16
	VirtualScanCode uint16
	UnicodeChar     uint16
	ControlKeyState uint32
}

func readTTYPassword(ctx context.Context, f *os.File, pw io.Writer, prompt string) (string, error) {
	return readTTYPasswordWithBanner(ctx, f, pw, prompt, nil)
}

func readTTYPasswordWithBanner(ctx context.Context, f *os.File, pw io.Writer, prompt string, beforePrompt func() error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	h := windows.Handle(f.Fd())

	var oldMode uint32
	if err := windows.GetConsoleMode(h, &oldMode); err != nil {
		return "", err
	}

	// Disable echo, line buffering, processed input (Ctrl+C delivered as key event),
	// and virtual terminal input so ReadConsoleInputW yields clean UnicodeChar key events.
	// This function owns the sole SetConsoleMode restore strictly after the read loop exits.
	rawMode := oldMode &^ (windows.ENABLE_ECHO_INPUT |
		windows.ENABLE_LINE_INPUT |
		windows.ENABLE_PROCESSED_INPUT |
		windows.ENABLE_VIRTUAL_TERMINAL_INPUT)
	if err := windows.SetConsoleMode(h, rawMode); err != nil {
		return "", err
	}
	restored := false
	restoreConsole := func() {
		if !restored {
			restored = true
			_ = windows.SetConsoleMode(h, oldMode)
		}
	}
	defer restoreConsole()

	cancelEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(cancelEv)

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
			_ = windows.SetEvent(cancelEv)
		case <-ctx.Done():
			_ = windows.SetEvent(cancelEv)
		case <-stopWatch:
		}
	}()

	if beforePrompt != nil {
		if err := beforePrompt(); err != nil {
			close(stopWatch)
			<-watchDone
			return "", err
		}
	}

	if _, err := io.WriteString(pw, prompt); err != nil {
		close(stopWatch)
		<-watchDone
		return "", err
	}

	raw, readErr := readWindowsConsoleSecretLoop(ctx, h, cancelEv, &signaled)

	close(stopWatch)
	<-watchDone

	if readErr != nil {
		clear(raw)
		flushWindowsConsoleInput(h)
		restoreConsole()
		_, _ = io.WriteString(pw, "\n")
		return "", readErr
	}

	secret := string(raw)
	clear(raw)
	restoreConsole()
	_, _ = io.WriteString(pw, "\n")
	return secret, nil
}

func readWindowsConsoleSecretLoop(ctx context.Context, h, cancelEv windows.Handle, signaled *atomic.Bool) ([]byte, error) {
	var (
		raw           []byte
		highSurrogate rune
		runeBuf       [utf8.UTFMax]byte
	)
	defer clear(runeBuf[:])

	handles := []windows.Handle{h, cancelEv}
	for {
		if signaled.Load() {
			return raw, ErrInterrupted
		}
		if err := ctx.Err(); err != nil {
			return raw, err
		}

		waitRes, err := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
		if err != nil {
			return raw, err
		}
		if signaled.Load() {
			return raw, ErrInterrupted
		}
		if err := ctx.Err(); err != nil {
			return raw, err
		}
		if waitRes == windows.WAIT_OBJECT_0+1 {
			if signaled.Load() {
				return raw, ErrInterrupted
			}
			if err := ctx.Err(); err != nil {
				return raw, err
			}
			return raw, ErrInterrupted
		}
		if waitRes != windows.WAIT_OBJECT_0 {
			return raw, io.EOF
		}

		rec, ok, rErr := readOneConsoleInput(h)
		if rErr != nil {
			return raw, rErr
		}
		if !ok || rec.EventType != winConsoleKeyEvent {
			continue
		}
		ke := (*winConsoleKeyEventRecord)(unsafe.Pointer(&rec.Event[0]))
		if ke.KeyDown == 0 {
			continue
		}

		ch := ke.UnicodeChar
		if ch == 0 {
			// Handle Ctrl+C even when UnicodeChar is 0.
			if ke.VirtualKeyCode == 'C' && ke.ControlKeyState&winCtrlMask != 0 {
				return raw, ErrInterrupted
			}
			continue
		}

		switch ch {
		case '\r':
			consumeOptionalWindowsLF(h)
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
		case 0x08: // Backspace
			highSurrogate = 0
			raw = popLastUTF8RuneAndZeroWin(raw)
		case 0x15: // Ctrl+U
			highSurrogate = 0
			clear(raw)
			raw = raw[:0]
		default:
			r := rune(ch)
			if utf16.IsSurrogate(r) {
				if highSurrogate == 0 {
					highSurrogate = r
					continue
				}
				r = utf16.DecodeRune(highSurrogate, r)
				highSurrogate = 0
			} else {
				highSurrogate = 0
			}
			if r >= 0x20 || r == '\t' {
				rep := max(1, int(ke.RepeatCount))
				n := utf8.EncodeRune(runeBuf[:], r)
				for range rep {
					raw = append(raw, runeBuf[:n]...)
				}
				clear(runeBuf[:])
			}
		}
	}
}

func readOneConsoleInput(h windows.Handle) (winConsoleInputRecord, bool, error) {
	var rec winConsoleInputRecord
	var count uint32
	r1, _, err := procReadConsoleInputW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(&rec)),
		1,
		uintptr(unsafe.Pointer(&count)),
	)
	if r1 == 0 {
		return winConsoleInputRecord{}, false, err
	}
	return rec, count > 0, nil
}

func peekOneConsoleInput(h windows.Handle) (winConsoleInputRecord, bool, error) {
	var rec winConsoleInputRecord
	var count uint32
	r1, _, err := procPeekConsoleInputW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(&rec)),
		1,
		uintptr(unsafe.Pointer(&count)),
	)
	if r1 == 0 {
		return winConsoleInputRecord{}, false, err
	}
	return rec, count > 0, nil
}

func consumeOptionalWindowsLF(h windows.Handle) {
	rec, ok, err := peekOneConsoleInput(h)
	if err != nil || !ok || rec.EventType != winConsoleKeyEvent {
		return
	}
	ke := (*winConsoleKeyEventRecord)(unsafe.Pointer(&rec.Event[0]))
	if ke.KeyDown != 0 && ke.UnicodeChar == '\n' {
		_, _, _ = readOneConsoleInput(h)
	}
}

func flushWindowsConsoleInput(h windows.Handle) {
	_, _, _ = procFlushConsoleInputBuf.Call(uintptr(h))
}

func popLastUTF8RuneAndZeroWin(b []byte) []byte {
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
