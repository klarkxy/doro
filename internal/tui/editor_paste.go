package tui

import (
	"context"
	"strings"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-ttyadapter"
	"github.com/nyaosorg/go-ttyadapter/fav"
)

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// Request bracketed paste only while reading a line on the default
// terminal. The adapter retains ownership of raw mode and device lifetime.
func installPromptKeys(ctx context.Context, ed *readline.Editor, input *lineInput) func() {
	ed.Init()
	tty, after, out := ed.Tty, ed.AfterCommand, ed.Out
	_, standard := tty.(*fav.Tty)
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
// adapters can deliver entire markers or a single, already grouped event.
func readTerminalKey(tty ttyadapter.Tty) (string, error) {
	key, _, err := readTerminalKeyWithUnread(tty, false)
	return key, err
}

func readTerminalKeyWithUnread(tty ttyadapter.Tty, allowStandaloneEsc bool) (string, string, error) {
	key, err := tty.GetKey()
	if err != nil || !strings.HasPrefix(key, keys.Escape) {
		return key, "", err
	}
	// In confirmation mode, standalone Esc denies immediately without blocking
	// for a second keystroke (real bracketed paste markers start with "\x1b[").
	if allowStandaloneEsc && key == keys.Escape {
		return key, "", nil
	}
	for len(key) < len(pasteStart) && strings.HasPrefix(pasteStart, key) {
		last, err := tty.GetKey()
		if err != nil {
			return "", "", err
		}
		if !strings.HasPrefix(pasteStart, key+last) {
			// Not a bracketed paste prefix: preserve both key and the peeked key.
			return key, last, nil
		}
		key += last
	}
	if !strings.HasPrefix(key, pasteStart) {
		return key, "", nil
	}
	var block strings.Builder
	block.WriteString(key)
	for !strings.HasSuffix(block.String(), pasteEnd) {
		part, err := tty.GetKey()
		if err != nil {
			return "", "", err
		}
		block.WriteString(part)
	}
	return strings.TrimSuffix(block.String(), pasteEnd), "", nil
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
