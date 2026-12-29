package tui

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter"
	"github.com/nyaosorg/go-ttyadapter/auto"
	"github.com/nyaosorg/go-ttyadapter/fav"
)

const (
	pasteStart     = "\x1b[200~"
	pasteEnd       = "\x1b[201~"
	escPeekTimeout = 25 * time.Millisecond
)

type bufferedTty interface {
	Buffered() bool
}

type peekResult struct {
	key string
	err error
}

// asyncPeekTty serializes GetKey and Close for custom ttyadapter.Tty
// implementations that lack synchronous Buffered() lookahead (and are neither
// *fav.Tty nor *auto.Pilot). If an Esc lookahead times out while a read is
// still blocked in inner.GetKey(), Close() defers closing inner until that
// read completes so go-readline-ny's defer Tty.Close() never races with GetKey().
type asyncPeekTty struct {
	inner ttyadapter.Tty

	mu            sync.Mutex
	open          bool
	peeking       bool
	pending       chan peekResult
	closeDeferred bool
}

func wrapPeekableTty(tty ttyadapter.Tty) ttyadapter.Tty {
	if tty == nil {
		return nil
	}
	if _, ok := tty.(*standardTty); ok {
		return tty
	}
	if _, ok := tty.(*fav.Tty); ok {
		return tty
	}
	if _, ok := tty.(*auto.Pilot); ok {
		return tty
	}
	if _, ok := tty.(bufferedTty); ok {
		return tty
	}
	if _, ok := tty.(*asyncPeekTty); ok {
		return tty
	}
	return &asyncPeekTty{inner: tty}
}

func (a *asyncPeekTty) Open(onResize func(int, int)) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open || a.peeking || a.inner.IsOpen() {
		a.open = true
		a.closeDeferred = false
		return nil
	}
	if err := a.inner.Open(onResize); err != nil {
		return err
	}
	a.open = true
	a.closeDeferred = false
	return nil
}

func (a *asyncPeekTty) IsOpen() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.open || a.peeking {
		return true
	}
	return a.inner.IsOpen()
}

func (a *asyncPeekTty) Size() (int, int, error) {
	return a.inner.Size()
}

func (a *asyncPeekTty) GetKey() (string, error) {
	a.mu.Lock()
	ch := a.pending
	a.pending = nil
	a.mu.Unlock()
	if ch != nil {
		res := <-ch
		return res.key, res.err
	}
	return a.inner.GetKey()
}

func (a *asyncPeekTty) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.peeking {
		// Leave inner open until the in-flight peek goroutine exits so
		// inner.Close() never races with inner.GetKey().
		a.closeDeferred = true
		return nil
	}
	if !a.open && !a.inner.IsOpen() {
		return nil
	}
	a.open = false
	a.closeDeferred = false
	return a.inner.Close()
}

func (a *asyncPeekTty) peekNext(timeout time.Duration) (string, bool, error) {
	a.mu.Lock()
	ch := a.pending
	if ch == nil {
		ch = make(chan peekResult, 1)
		a.pending = ch
		a.peeking = true
		go func(out chan peekResult) {
			k, err := a.inner.GetKey()
			// Clear peeking (and run any deferred Close) BEFORE sending on
			// buffered out so any caller receiving <-out happens-after this
			// goroutine has completely finished touching a.peeking and a.inner.
			a.mu.Lock()
			a.peeking = false
			if a.closeDeferred {
				a.open = false
				a.closeDeferred = false
				_ = a.inner.Close()
			}
			a.mu.Unlock()
			out <- peekResult{key: k, err: err}
		}(ch)
	}
	a.mu.Unlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		a.mu.Lock()
		if a.pending == ch {
			a.pending = nil
		}
		a.mu.Unlock()
		return res.key, true, res.err
	case <-timer.C:
		return "", false, nil
	}
}

// Request bracketed paste only while reading a line on the default
// terminal. The adapter retains ownership of raw mode and device lifetime.
func installPromptKeys(ctx context.Context, ed *readline.Editor, input *lineInput) func() {
	ed.Init()
	tty, after, out := ed.Tty, ed.AfterCommand, ed.Out
	standard := isStandardTty(tty)
	if standard {
		out.WriteString("\x1b[?2004h")
	}
	ed.Tty = &promptKeys{Tty: tty, input: input, ctx: ctx}
	ed.AfterCommand = func(b *readline.Buffer) {
		if after != nil {
			after(b)
		}
		// Clearing the whole draft re-enables typed commands and Ctrl+/.
		if len(b.Buffer) == 0 {
			input.literal = false
		}
	}
	return func() {
		ed.Tty, ed.AfterCommand = tty, after
		if standard {
			out.WriteString("\x1b[?2004l")
			out.Flush()
		}
	}
}

// Keep a marked paste together even when draining a superseded prompt.
// tty10pe returns ESC [ 2 0 0 and the final '~' as separate keys. Other
// adapters can deliver entire markers, single-byte escape fragments, or
// a single, already grouped event.
func readTerminalKey(tty ttyadapter.Tty) (string, error) {
	key, _, err := readTerminalKeyWithUnread(tty, false)
	return key, err
}

func readTerminalKeyWithUnread(tty ttyadapter.Tty, allowStandaloneEsc bool) (string, []string, error) {
	var (
		key string
		err error
	)
	if allowStandaloneEsc {
		if st, ok := tty.(*standardTty); ok {
			key, err = st.getKeyAllowStandaloneEsc(escPeekTimeout)
		} else {
			key, err = tty.GetKey()
		}
	} else {
		key, err = tty.GetKey()
	}
	if err != nil || !strings.HasPrefix(key, keys.Escape) {
		return key, nil, err
	}

	// In confirmation mode, standalone Esc denies immediately without blocking
	// for a second keystroke. When an adapter can split bracketed paste
	// ("\x1b[200~") starting with single-byte "\x1b", peek safely before
	// treating it as standalone Esc so pasted payloads never abort or leak.
	if allowStandaloneEsc && key == keys.Escape {
		switch a := tty.(type) {
		case *standardTty:
			// standardTty already performed bounded Esc-prefix lookahead at the raw
			// byte layer, returning "\x1b" only when no escape/paste sequence followed.
			return key, nil, nil
		case *fav.Tty:
			// tty10pe buffers "\x1b", "\x1b[", "\x1b[2", "\x1b[20" internally
			// and delivers "\x1b[200" + "~" for bracketed paste, never "\x1b".
			return key, nil, nil
		case *auto.Pilot:
			if len(a.Text) == 0 || !strings.HasPrefix(pasteStart, key+a.Text[0]) {
				return key, nil, nil
			}
		case bufferedTty:
			if !a.Buffered() {
				return key, nil, nil
			}
		case *asyncPeekTty:
			next, ok, peekErr := a.peekNext(escPeekTimeout)
			if peekErr != nil {
				return "", nil, peekErr
			}
			if !ok {
				return key, nil, nil
			}
			if !strings.HasPrefix(pasteStart, key+next) {
				return key, []string{next}, nil
			}
			key += next
		default:
			return key, nil, nil
		}
	}

	for len(key) < len(pasteStart) && strings.HasPrefix(pasteStart, key) {
		var last string
		var readErr error
		if allowStandaloneEsc {
			switch a := tty.(type) {
			case *standardTty:
				var ok bool
				last, ok, readErr = a.getKeyBounded(escPeekTimeout)
				if readErr == nil && !ok {
					return key, nil, nil
				}
			case *auto.Pilot:
				if len(a.Text) == 0 {
					return key, nil, nil
				}
				last, readErr = a.GetKey()
			case bufferedTty:
				if !a.Buffered() {
					return key, nil, nil
				}
				last, readErr = tty.GetKey()
			case *asyncPeekTty:
				var ok bool
				last, ok, readErr = a.peekNext(escPeekTimeout)
				if readErr == nil && !ok {
					return key, nil, nil
				}
			default:
				last, readErr = tty.GetKey()
			}
		} else {
			last, readErr = tty.GetKey()
		}
		if readErr != nil {
			return "", nil, readErr
		}
		if !strings.HasPrefix(pasteStart, key+last) {
			// Not a bracketed paste prefix: preserve both key and the peeked key.
			return key, []string{last}, nil
		}
		key += last
	}
	if !strings.HasPrefix(key, pasteStart) {
		return key, nil, nil
	}
	var block strings.Builder
	block.WriteString(key)
	for !strings.HasSuffix(block.String(), pasteEnd) {
		part, err := tty.GetKey()
		if err != nil {
			return "", nil, err
		}
		block.WriteString(part)
	}
	return strings.TrimSuffix(block.String(), pasteEnd), nil, nil
}

func (k *promptKeys) GetKey() (string, error) {
	key, err := k.readKey()
	if err != nil {
		return "", err
	}
	if text, pasted := strings.CutPrefix(key, pasteStart); pasted {
		k.input.literal = true
		// Quote control keys and escape sequences for SelfInserter. Do
		// not prefix ordinary text: double Escape + "[D" is Alt+Left.
		if len(text) == 1 || strings.HasPrefix(text, keys.Escape) {
			text = keys.Escape + keys.Escape + text
		}
		return text, nil
	}
	// Pasted questions can be recalled verbatim, including ".mode js".
	switch key {
	case keys.Up, keys.Down, keys.CtrlP, keys.CtrlN, keys.CtrlR, keys.CtrlY, keys.AltV:
		k.input.literal = true
	}
	return key, nil
}
