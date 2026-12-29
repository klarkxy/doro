//go:build windows

package tui

import (
	"context"
	"os"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/term"
)

const defaultTTYDevicePath = "CONIN$"

func enableDefaultTTYVirtualTerminal(handle int) (func(), error) {
	h := windows.Handle(handle)
	var orig uint32
	if err := windows.GetConsoleMode(h, &orig); err != nil {
		return func() {}, err
	}
	bits := orig | windows.ENABLE_VIRTUAL_TERMINAL_INPUT
	if err := windows.SetConsoleMode(h, bits); err != nil {
		return func() {}, err
	}
	return func() { _ = windows.SetConsoleMode(h, orig) }, nil
}

func watchDefaultTTYResize(onResize func(int, int)) (func(), error) {
	w, h, err := term.GetSize(int(os.Stderr.Fd()))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func(lastW, lastH int) {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if nw, nh, err := term.GetSize(int(os.Stderr.Fd())); err == nil && (nw != lastW || nh != lastH) {
					onResize(nw, nh)
					lastW, lastH = nw, nh
				}
			}
		}
	}(w, h)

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
		h := windows.Handle(fd)
		ready, wErr := waitWindowsConsoleKeyReady(h, time.Now().Add(timeout))
		if wErr != nil {
			return nil, false, wErr
		}
		if !ready {
			return nil, false, nil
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

// waitWindowsConsoleKeyReady waits until CONIN$ has a readable key-down character
// event ready for devTty.Read (ReadFile under ENABLE_VIRTUAL_TERMINAL_INPUT),
// draining non-character console events (focus, resize, key-up) so ReadFile
// never blocks past deadline.
func waitWindowsConsoleKeyReady(h windows.Handle, deadline time.Time) (bool, error) {
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return false, nil
		}
		ms := uint32(rem.Milliseconds())
		if ms == 0 {
			ms = 1
		}
		res, err := windows.WaitForSingleObject(h, ms)
		if err != nil {
			return false, err
		}
		if res == uint32(windows.WAIT_TIMEOUT) {
			return false, nil
		}
		if res != windows.WAIT_OBJECT_0 {
			return false, nil
		}

		rec, ok, pErr := peekOneConsoleInput(h)
		if pErr != nil {
			return false, pErr
		}
		if !ok {
			continue
		}
		if rec.EventType == winConsoleKeyEvent {
			ke := (*winConsoleKeyEventRecord)(unsafe.Pointer(&rec.Event[0]))
			if ke.KeyDown != 0 && ke.UnicodeChar != 0 {
				return true, nil
			}
		}
		// Discard non-character/key-up event so WaitForSingleObject doesn't spin
		// and devTty.Read won't block waiting for an actual character.
		_, _, _ = readOneConsoleInput(h)
	}
}
