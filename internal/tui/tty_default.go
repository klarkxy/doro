package tui

import (
	"io"
	"os"
	"time"
	"unicode/utf8"

	"github.com/nyaosorg/go-ttyadapter"
	"github.com/nyaosorg/go-ttyadapter/fav"
	"golang.org/x/term"
)

// standardTty is the default interactive terminal adapter for ReadlineEditor.
// It matches tty10pe's key decoding (arrow keys, function keys, bracketed paste)
// while adding bounded Esc-prefix lookahead in confirmation mode so a standalone
// Esc press immediately denies an approval prompt without blocking for a second
// keystroke.
type standardTty struct {
	devTty   *os.File
	disable  func()
	cancel   func()
	buf      []byte
	OnPrefix func(string)
}

func newStandardTty() *standardTty {
	return &standardTty{}
}

func isStandardTty(tty ttyadapter.Tty) bool {
	if tty == nil {
		return false
	}
	switch tty.(type) {
	case *standardTty, *fav.Tty:
		return true
	default:
		return false
	}
}

func (tt *standardTty) fd() int {
	return int(tt.devTty.Fd())
}

func (tt *standardTty) SetOnPrefix(f func(string)) (original func(string)) {
	original = tt.OnPrefix
	tt.OnPrefix = f
	return
}

func (tt *standardTty) IsOpen() bool {
	return tt.devTty != nil
}

func (tt *standardTty) Buffered() bool {
	return len(tt.buf) > 0
}

func (tt *standardTty) Open(onResize func(int, int)) (err error) {
	defer func() {
		if err != nil {
			_ = tt.Close()
		}
	}()

	if tt.devTty == nil {
		tt.devTty, err = os.OpenFile(defaultTTYDevicePath, os.O_RDWR, 0o666)
		if err != nil {
			return err
		}
	}
	if tt.disable == nil {
		tt.disable, err = enableDefaultTTYVirtualTerminal(tt.fd())
		if err != nil {
			return err
		}
	}
	if onResize != nil && tt.cancel == nil {
		tt.cancel, err = watchDefaultTTYResize(onResize)
		if err != nil {
			return err
		}
	}
	return nil
}

func (tt *standardTty) Close() error {
	if tt.cancel != nil {
		tt.cancel()
		tt.cancel = nil
	}
	if tt.disable != nil {
		tt.disable()
		tt.disable = nil
	}
	if tt.devTty != nil {
		err := tt.devTty.Close()
		tt.devTty = nil
		return err
	}
	return nil
}

func (tt *standardTty) Size() (int, int, error) {
	return term.GetSize(int(os.Stderr.Fd()))
}

func (tt *standardTty) GetKey() (string, error) {
	return decodeStandardKey(&tt.buf, tt.readChunk, tt.OnPrefix, false, false, 0)
}

func (tt *standardTty) getKeyAllowStandaloneEsc(timeout time.Duration) (string, error) {
	return decodeStandardKey(&tt.buf, tt.readChunk, tt.OnPrefix, true, false, timeout)
}

func (tt *standardTty) getKeyBounded(timeout time.Duration) (string, bool, error) {
	key, err := decodeStandardKey(&tt.buf, tt.readChunk, tt.OnPrefix, true, true, timeout)
	if err != nil {
		return "", false, err
	}
	if key == "" {
		return "", false, nil
	}
	return key, true, nil
}

func (tt *standardTty) readChunk(timeout time.Duration) ([]byte, bool, error) {
	return readDefaultTTYChunk(tt.devTty, timeout)
}

// decodeStandardKey decodes one physical key or escape sequence from buf/readChunk.
// When allowStandaloneEsc is true, an escape sequence prefix waits at most escTimeout
// for continuation bytes before returning the prefix (e.g. standalone "\x1b").
// When boundInitial is also true, even the initial chunk read waits at most escTimeout
// and returns ("", nil) on timeout without blocking.
func decodeStandardKey(
	buf *[]byte,
	readChunk func(timeout time.Duration) ([]byte, bool, error),
	onPrefix func(string),
	allowStandaloneEsc bool,
	boundInitial bool,
	escTimeout time.Duration,
) (string, error) {
	var key string
	for {
		if len(*buf) == 0 {
			var timeout time.Duration
			if allowStandaloneEsc && (key != "" || boundInitial) {
				timeout = escTimeout
			}
			chunk, ok, err := readChunk(timeout)
			if err != nil {
				if key != "" {
					return key, nil
				}
				return "", err
			}
			if !ok || len(chunk) == 0 {
				if key != "" {
					return key, nil
				}
				if boundInitial && timeout > 0 {
					return "", nil
				}
				return "", io.EOF
			}
			*buf = append(*buf, chunk...)
		}
		_, size := utf8.DecodeRune(*buf)
		key += string((*buf)[:size])
		*buf = (*buf)[size:]
		switch key {
		case "\x1B", "\x1B[", "\x1B[1", "\x1B[15", "\x1B[16", "\x1B[17",
			"\x1B[18", "\x1B[1;", "\x1B[1;5", "\x1B[2", "\x1B[20",
			"\x1B[21", "\x1B[23", "\x1B[24", "\x1B[3", "\x1B[5",
			"\x1B[5;", "\x1B[5;5", "\x1B[6", "\x1B[6;", "\x1B[6;5", "\x1B[O":
			if onPrefix != nil {
				onPrefix(key)
			}
		case "\x1B\x1B":
			key = "\x1B"
		default:
			return key, nil
		}
	}
}
