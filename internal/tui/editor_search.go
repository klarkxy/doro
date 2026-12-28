package tui

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
)

// readline v1.16.2 emits only the prefix that fits its original ViewWidth.
// Keep the full query and selected entry until paint time. Use readline's
// normal replacement operation on acceptance so the draft remains undoable.
var searchBackward = &readline.GoCommand{Name: "ISEARCH_BACKWARD", Func: searchHistory}

func searchHistory(ctx context.Context, b *readline.Buffer) readline.Result {
	t, ok := b.Tty.(*promptTTY)
	if !ok {
		return readline.CmdISearchBackward.Call(ctx, b)
	}
	history := b.History
	index := history.Len() - 1
	query, match := "", ""
	for {
		key, err := t.searchKey("(i-search)[" + query + "]:" + match)
		if err != nil {
			// A readline command cannot return an I/O error directly.
			t.searchErr = err
			return readline.CONTINUE
		}
		switch key {
		case keys.Enter:
			if len(b.Buffer) == 0 {
				// ReplaceAndRepaint would join this insertion to the
				// previous undo record when there is nothing to delete.
				b.Cursor = b.InsertString(0, match)
			} else {
				b.Cursor = len(b.Buffer)
				b.ReplaceAndRepaint(0, match)
			}
			return readline.CONTINUE
		case keys.CtrlC, keys.CtrlG, keys.Escape:
			return readline.CONTINUE
		case keys.CtrlR, keys.CtrlS:
			// Backward search wraps. Forward search stops at the newest entry.
			step := -1
			if key == keys.CtrlS {
				step = 1
			}
			for i := index + step; i < history.Len(); i += step {
				if i < 0 {
					i = history.Len() - 1
				}
				if i == index {
					break
				}
				line := history.At(i)
				if line != match && searchContains(line, query) {
					index, match = i, line
					break
				}
			}
			continue
		case keys.CtrlH, keys.Backspace:
			_, n := utf8.DecodeLastRuneInString(query)
			query = query[:len(query)-n]
		default:
			r, _ := utf8.DecodeRuneInString(key)
			if unicode.IsControl(r) {
				continue
			}
			query += string(r)
		}

		match = ""
		for i := history.Len() - 1; i >= 0; i-- {
			if line := history.At(i); searchContains(line, query) {
				index, match = i, line
				break
			}
		}
	}
}

func searchContains(line, query string) bool {
	return strings.Contains(strings.ToUpper(line), strings.ToUpper(query))
}

func (t *promptTTY) searchKey(text string) (string, error) {
	cells := readline.StringToMoji(text)
	column := 0
	for i, cell := range cells {
		cells[i], _ = fitTab(cell, column)
		column += renderedCell(cells[i]).width
	}
	t.mu.Lock()
	t.feedback = cells
	t.showSearch()
	t.mu.Unlock()
	key, err := t.readKey()
	t.mu.Lock()
	t.feedback = nil
	t.mu.Unlock()
	return key, err
}

// readline holds its command lock during search. On resize replace the old
// prompt with one bounded feedback row until the normal edit can be redrawn.
func (t *promptTTY) showSearch() {
	column, left := 0, int(t.buffer.ViewWidth())
	if t.pendingWidth > 0 {
		t.clearPrompt(t.pendingWidth)
		t.searchWidth = t.pendingWidth
		left = t.searchWidth - 1
	} else if !t.wrapped {
		column = t.columns
	}

	// Always take the suffix of the complete match, without splitting a cell.
	start := len(t.feedback)
	for start > 0 {
		left -= renderedCell(t.feedback[start-1]).width
		if left < 0 {
			break
		}
		start--
	}
	cells := t.feedback[start:]
	fmt.Fprintf(t.out, "\x1b[%dG", column+1)
	t.oldPrefix = make([]reflowCell, len(cells))
	for i, cell := range cells {
		cell.PrintTo(t.out)
		t.oldPrefix[i] = renderedCell(cell)
	}
	_, _ = t.out.WriteString("\x1b[0K")
	t.out.Flush()
}
