package tui

import (
	"context"
	"io"
	"slices"
	"strings"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/moji"
)

// readline v1.16.2 narrows the display column to int16 in refreshColor,
// even on a throwaway paint. Hide fitted tabs from its *moji.Tab assertion
// so it cannot replace a valid tab stop with a negative slice offset.
type fittedTab struct {
	readline.Moji
	base *moji.Tab
}

// Only the base tab has a tab stop. After a joiner, a tab is a raw
// zero-column code point, even when the base is an ordinary character.
func cellTabs(m readline.Moji) (base *moji.Tab, hasTab bool) {
	for {
		switch v := m.(type) {
		case fittedTab:
			return v.base, true
		case moji.ZeroWidthJoinSequence:
			hasTab = hasTab || v[1] == moji.RawCodePoint('\t')
			m = v[0]
		case moji.ModifierSequence:
			m = v[0]
		case moji.VariationSequence:
			m = v[0]
		case *moji.Tab:
			return v, true
		default:
			return nil, hasTab
		}
	}
}

// Both the editor and search can pass column 32767. Narrow only the
// remainder at the four-column tab stop, never the absolute column.
func fitTab(m readline.Moji, column int) (readline.Moji, bool) {
	tab, hasTab := cellTabs(m)
	if !hasTab {
		return m, false
	}
	if _, fitted := m.(fittedTab); !fitted {
		m = fittedTab{m, tab}
	}
	if tab == nil {
		return m, false
	}
	before := tab.Width()
	tab.SetPosition(int16(column % 4))
	return m, tab.Width() != before
}

func (m fittedTab) PrintTo(w io.Writer) {
	if _, ok := w.(*strings.Builder); ok {
		// Count original bytes for highlighting, including any joined runes.
		_, _ = m.WriteTo(w)
		return
	}
	if tab, ok := m.Moji.(*moji.Tab); ok {
		tab.PrintTo(w)
		return
	}
	// Modifier and variation sequences call WriteTo on their base.
	// Expand the tab in the rendered copy, keeping their cursor escapes.
	var rendered strings.Builder
	m.Moji.PrintTo(&rendered)
	text := strings.ReplaceAll(rendered.String(), "\u200d\t", "\u200d")
	if m.base != nil && strings.ContainsRune(text, '\t') {
		text = strings.Replace(text, "\t", strings.Repeat(" ", int(m.base.Width())), 1)
	}
	_, _ = io.WriteString(w, text)
}

// Coloring.Init runs before refreshColor walks newly created cells, even
// on a highlight cache hit (e.g. two identical history entries). Use it
// only for the discarded edit pass. The visible pass uses normal highlights.
type stagedPaint struct{ tty *promptTTY }

//nolint:staticcheck // SA1019: intentionally implements readline.Coloring.Init to fit cells before refreshColor.
func (p stagedPaint) Init() readline.ColorSequence {
	// Composition can repaint between deleting the base and reinserting
	// it. Until the command releases readline's lock we cannot resize
	// the view, so its next ResetViewStart must still fit every cell.
	p.tty.fitCells(int(p.tty.buffer.ViewWidth()))
	return 0
}

//nolint:staticcheck // SA1019: required by readline.Coloring interface.
func (stagedPaint) Next(rune) readline.ColorSequence { return 0 }

// Keep WriteTo and Len intact for submission, history, undo and composition.
type clippedMoji struct{ readline.Moji }

func (clippedMoji) Width() readline.WidthT { return 1 }

func (m clippedMoji) PrintTo(w io.Writer) {
	// readline's refreshColor prints non-rune cells into a strings.Builder
	// to advance through the original UTF-8 highlight map. Only the actual
	// terminal paint (a bufio.Writer) should see the placeholder.
	if _, ok := w.(*strings.Builder); ok {
		_, _ = m.WriteTo(w)
		return
	}
	_, _ = io.WriteString(w, "?")
}

func originalMoji(m readline.Moji) readline.Moji {
	if c, ok := m.(clippedMoji); ok {
		return c.Moji
	}
	return m
}

// readline's MojiToRune only recognizes its own concrete types. Use the
// original cells for word boundaries, keeping the fitted ones for repaint.
func bindWordCommands(ed *readline.Editor) {
	bind := func(cmd *readline.GoCommand, codes ...keys.Code) {
		action := readline.AnonymousCommand(func(ctx context.Context, b *readline.Buffer) readline.Result {
			tty, ok := b.Tty.(*promptTTY)
			if ok && tty.hasTabs && cmd != readline.CmdForwardWord && cmd != readline.CmdBackwardWord {
				tty.stageEdit()
			}
			if !ok || !tty.clipped {
				return cmd.Call(ctx, b)
			}
			editClippedWord(b, cmd)
			b.RepaintAfterPrompt()
			return readline.CONTINUE
		})
		for _, code := range codes {
			ed.BindKey(code, action)
		}
	}
	bind(readline.CmdUnixWordRubout, keys.CtrlW)
	bind(readline.CmdBackwardWord, keys.AltB, keys.CtrlLeft, keys.Escape+keys.Left)
	bind(readline.CmdForwardWord, keys.AltF, keys.CtrlRight, keys.Escape+keys.Right)
	bind(readline.CmdBackwardKillWord, keys.AltBackspace, keys.Escape+keys.CtrlW)
	bind(readline.CmdKillWord, keys.AltD)
}

func editClippedWord(b *readline.Buffer, cmd *readline.GoCommand) {
	space := func(i int) bool { return moji.IsSpaceMoji(originalMoji(b.Buffer[i].Moji)) }
	pos := b.Cursor
	if cmd == readline.CmdForwardWord || cmd == readline.CmdKillWord {
		for pos < len(b.Buffer) && space(pos) {
			pos++
		}
		for pos < len(b.Buffer) && !space(pos) {
			pos++
		}
		if cmd == readline.CmdKillWord {
			b.Delete(b.Cursor, pos-b.Cursor)
		} else {
			b.Cursor = pos
		}
		return
	}

	for pos > 0 && space(pos-1) {
		pos--
	}
	if cmd == readline.CmdUnixWordRubout {
		// Ctrl+W respects readline's quote delimiters and updates the clipboard.
		prefix := readline.Buffer{Editor: &readline.Editor{Cursor: pos}, Buffer: slices.Clone(b.Buffer[:pos])}
		for i := range prefix.Buffer {
			prefix.Buffer[i].Moji = originalMoji(prefix.Buffer[i].Moji)
		}
		pos = prefix.CurrentWordTop()
		_ = b.Clipboard.Write(b.SubString(pos, b.Cursor))
	} else {
		for pos > 0 && !space(pos-1) {
			pos--
		}
	}
	if cmd != readline.CmdBackwardWord {
		b.Delete(pos, b.Cursor-pos)
	}
	b.Cursor = pos
}
