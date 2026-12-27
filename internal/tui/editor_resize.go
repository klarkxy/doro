package tui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/clipperhouse/uax29/v2/graphemes"
	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/moji"
	"github.com/nyaosorg/go-ttyadapter"
	"github.com/nyaosorg/go-ttyadapter/fav"
)

// Reserve space for the largest escaped rune before any input arrives.
const minEditWidth = int(readline.ScrollMargin) + len("<10FFFF>")

// promptTTY belongs to a single ReadLine. Resize notifications can arrive on a
// different goroutine, including during startup, editing commands and teardown.
// Only touch the buffer while readline is waiting for the next top-level key.
type promptTTY struct {
	ttyadapter.Tty
	promptPrefix string // Earlier rows, written only on a full prompt paint.
	prompt       string
	columns      int
	width        int // physical terminal width
	minWidth     int // scroll margin plus the widest display cell
	ownsTTY      bool
	wrapped      bool
	clipped      bool
	hasTabs      bool
	buffer       *readline.Buffer
	inCommand    readline.Command
	quoted       string
	unread       string
	out          *bufio.Writer
	search       strings.Builder
	oldPrefix    []reflowCell // Non-nil during an off-screen edit, even for an empty prefix.

	mu            sync.Mutex
	waiting       bool
	feedback      []readline.Moji // Visible only while waiting for a search key.
	searchWidth   int             // Nonzero when feedback alone occupies the prompt row.
	pendingWidth  int
	pendingHeight int
	resize        func(int, int)
}

func readWithPrompt(ctx context.Context, ed *readline.Editor, prompt string) (string, error) {
	ed.Init() // Resolve the default TTY and install readline's own render hooks.
	// readline positions the input relative to the last prompt row.
	start := strings.LastIndexByte(prompt, '\n') + 1
	term := &promptTTY{Tty: ed.Tty, out: ed.Out, promptPrefix: prompt[:start], prompt: prompt[start:]}
	term.columns = int(readline.GetStringWidth(StripANSI(term.prompt)))
	coloring := ed.Coloring
	writer, render, after := ed.PromptWriter, ed.OnAfterRender, ed.AfterCommand
	ed.Tty, ed.PromptWriter = term, term.writePrompt
	ed.OnAfterRender = func(b *readline.Buffer, available int) {
		// The initial empty line is drawn before the first GetKey.
		term.buffer = b
		ed.OnAfterRender = render
		if render != nil {
			render(b, available)
		}
	}
	ed.AfterCommand = func(b *readline.Buffer) {
		term.buffer = b
		term.inCommand = nil
		if term.oldPrefix != nil {
			b.Out, b.Coloring = term.out, coloring
		}
		if after != nil {
			after(b)
		}
	}
	defer func() {
		ed.Out, ed.Coloring = term.out, coloring
		ed.Tty, ed.PromptWriter = term.Tty, writer
		ed.OnAfterRender, ed.AfterCommand = render, after
	}()
	if _, standard := term.Tty.(*fav.Tty); standard && runtime.GOOS == "linux" && !term.Tty.IsOpen() {
		// MakeRaw disables OPOST for the first paint as well as for Enter.
		if term.promptPrefix != "" {
			term.promptPrefix = strings.NewReplacer("\r\n", "\r\n", "\n", "\r\n").Replace(term.promptPrefix)
		}
		return readRawLine(ctx, ed)
	}
	return ed.ReadLine(ctx)
}

func (t *promptTTY) Size() (int, int, error) {
	// Size supersedes notifications from Open. Leave the lock free during
	// the measurement so a newer notification can queue for the first key.
	t.mu.Lock()
	t.pendingWidth = 0
	t.mu.Unlock()

	w, h, err := t.Tty.Size()
	t.width, t.minWidth = w, minEditWidth
	return t.layout(), h, err
}

func (t *promptTTY) layout() int {
	t.wrapped = t.width < t.columns+t.minWidth
	logical := max(t.width, t.minWidth)
	if limit := t.cellLimit(); limit > 0 {
		logical = min(logical, int(readline.ScrollMargin)+limit)
	}
	return logical
}

// Leave the rightmost column free when possible. Zero means unknown.
func (t *promptTTY) cellLimit() int {
	if t.width <= 1 {
		return t.width
	}
	return t.width - 1
}

func (t *promptTTY) writePrompt(w io.Writer) (int, error) {
	if t.waiting {
		// RepaintLastLine must not replay earlier rows over the input.
		if t.wrapped {
			return 0, nil
		}
		return io.WriteString(w, t.prompt)
	}
	if t.wrapped {
		return io.WriteString(w, t.promptPrefix+t.labelLine())
	}
	return io.WriteString(w, t.promptPrefix+t.prompt)
}

// Keep the mode and prompt glyph as long as they fit. Shorten the plain
// text only, so a clipped label cannot leave a partial color sequence.
func (t *promptTTY) labelLine() string {
	if t.prompt == "" {
		return ""
	}
	if t.columns < t.width {
		return t.prompt + "\r\n"
	}
	label := strings.TrimSpace(StripANSI(t.prompt))
	for label != "" && int(readline.GetStringWidth(label)) >= t.width {
		_, label, _ = strings.Cut(label, " ")
	}
	if label == "" {
		return ""
	}
	return label + "\r\n"
}

// Register readline's resize hook even for a caller-owned, already open
// TTY. An edit can change the required logical width without a resize event.
func (t *promptTTY) IsOpen() bool { return t.resize != nil }

func (t *promptTTY) Close() error {
	t.resize = nil
	if t.ownsTTY {
		return t.Tty.Close()
	}
	return nil
}

func (t *promptTTY) Open(resize func(int, int)) error {
	t.resize = resize
	if t.Tty.IsOpen() {
		return nil
	}
	t.ownsTTY = true
	return t.Tty.Open(t.onResize)
}

func (t *promptTTY) onResize(w, h int) {
	if w <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.pendingWidth, t.pendingHeight = w, h
	if t.feedback != nil {
		t.showSearch()
	} else if t.waiting {
		t.redraw()
	}
}

// Search can resize its own row while readline still holds the old layout.
func (t *promptTTY) visibleWidth() int {
	if t.searchWidth > 0 {
		return t.searchWidth
	}
	return t.width
}

// An already-open TTY owns its resize callback. Sample it after each
// blocking read, while it is still safe to repaint before dispatch.
func (t *promptTTY) readKey() (key string, err error) {
	key, t.unread = t.unread, ""
	if key == "" {
		key, err = t.Tty.GetKey()
	}
	// tty10pe can return an escape prefix together with the first byte
	// of a split rune. Only the final rune can need continuation bytes.
	start := len(key) - 1
	for start > 0 && !utf8.RuneStart(key[start]) {
		start--
	}
	for err == nil && start >= 0 && !utf8.FullRuneInString(key[start:]) {
		next, nextErr := t.Tty.GetKey()
		if nextErr != nil {
			return "", nextErr
		}
		if len(next) != 1 || utf8.RuneStart(next[0]) {
			t.unread = next
			break
		}
		key += next
	}
	if !t.ownsTTY && err == nil {
		if w, h, sizeErr := t.Tty.Size(); sizeErr == nil && w != t.visibleWidth() {
			t.onResize(w, h)
		}
	}
	return key, err
}

func (t *promptTTY) stageEdit() {
	t.oldPrefix = cursorPrefix(t.buffer)
	t.buffer.Out = bufio.NewWriter(io.Discard)
	t.buffer.Coloring = stagedPaint{t}
}

// Search writes directly to Out, bypassing fittedTab. Fold readline's
// space / save cursor / backspace / overprint / restore sequences into
// plain text before truncating or measuring the feedback.
func searchText(frame string) string {
	text := StripANSI(frame)
	if strings.Contains(text, "\x1b7") {
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\x1b7", ""), "\x1b8", "")
		var line []rune
		for _, r := range text {
			if r == '\b' && len(line) > 0 {
				line = line[:len(line)-1]
			} else {
				line = append(line, r)
			}
		}
		text = string(line)
	}
	return ExpandTabs(text, DefaultTabWidth)
}

// readline holds its command lock throughout incremental search. Forward
// each flushed frame, keeping the final edit off-screen. On resize replace
// the old prompt with a single bounded feedback row until the lock is free.
func (t *promptTTY) showSearch() {
	cells := t.feedback
	column := 0
	if t.pendingWidth > 0 {
		t.clearPrompt(t.pendingWidth)
		t.searchWidth = t.pendingWidth
		// Keep the result visible without splitting a display cell.
		start, left := len(cells), t.searchWidth-1
		for start > 0 {
			left -= renderedCell(cells[start-1]).width
			if left < 0 {
				break
			}
			start--
		}
		cells = cells[start:]
	} else if !t.wrapped {
		column = t.columns
	}
	fmt.Fprintf(t.out, "\x1b[%dG", column+1)
	t.oldPrefix = make([]reflowCell, len(cells))
	for i, cell := range cells {
		cell.PrintTo(t.out)
		t.oldPrefix[i] = renderedCell(cell)
	}
	t.out.WriteString("\x1b[0K")
	t.out.Flush()
}

func (t *promptTTY) GetKey() (string, error) {
	if t.inCommand != nil {
		if t.inCommand == readline.CmdQuotedInsert {
			return t.quoted, nil
		}
		if t.inCommand == readline.CmdISearchBackward {
			t.mu.Lock()
			t.feedback = readline.StringToMoji(searchText(t.search.String()))
			t.search.Reset()
			t.showSearch()
			t.mu.Unlock()
			key, err := t.readKey()
			t.mu.Lock()
			t.feedback = nil
			t.mu.Unlock()
			return key, err
		}
		return t.Tty.GetKey()
	}
	t.mu.Lock()
	t.waiting = true
	t.redraw()
	t.oldPrefix, t.searchWidth = nil, 0
	t.mu.Unlock()

	key, err := t.readKey()
	// Only the effective quoted-insert binding consumes another key. Wait
	// here so resize can still repaint before readline locks the command.
	var cmd readline.Command
	if err == nil && t.buffer != nil {
		cmd = t.buffer.LookupCommand(key)
	}
	if cmd == readline.CmdQuotedInsert {
		// QuotedInsert silently ignores read errors. Propagate them from
		// this top-level read before dispatching the command.
		t.quoted, err = t.readKey()
	}
	t.mu.Lock()
	t.waiting = false
	t.mu.Unlock()
	if err != nil {
		return "", err
	}

	if b := t.buffer; cmd != nil {
		switch cmd {
		case readline.CmdForwardChar, readline.CmdForwardCharOrAcceptPredict:
			// ForwardChar drops at most two cells. Bring the entire next
			// cell into view before the command writes directly.
			if b.Cursor < len(b.Buffer) && b.GetWidthBetween(b.ViewStart, b.Cursor+1) > b.ViewWidth() {
				b.RepaintAfterPrompt()
			}
		case readline.CmdISearchBackward:
			t.search.Reset()
			b.Out = bufio.NewWriter(&t.search)
			b.Coloring = stagedPaint{t}
		case readline.CmdSwapChar, readline.CmdPreviousHistory, readline.CmdNextHistory,
			readline.CmdQuotedInsert, readline.CmdUndo, readline.CmdYank, readline.CmdYankWithQuote:
			// History can force a wide cell on screen. A tab inserted,
			// restored or moved may scroll the view before its position
			// is known. Fit the result before the first visible paint.
			t.stageEdit()

			// In readline v1.16.2 the end-of-line swap records the undo
			// range starting past the pair. Swapping from the last cell
			// transposes the same pair and records its actual start.
			if cmd == readline.CmdSwapChar && b.Cursor == len(b.Buffer) && b.Cursor >= 2 {
				b.Cursor--
				b.ViewStart = min(b.ViewStart, b.Cursor)
			}
		case readline.CmdBackwardDeleteChar, readline.CmdDeleteChar, readline.CmdDeleteOrAbort, readline.CmdUnixLineDiscard:
			if t.hasTabs {
				t.stageEdit()
			}
		default:
			// Fitted tabs bypass refreshColor. Even an ordinary edit can
			// move the next tab stop before the first visible repaint.
			if s, ok := cmd.(readline.SelfInserter); ok && (t.hasTabs || strings.ContainsRune(string(s), '\t')) {
				t.stageEdit()
			}
		}
	}
	t.inCommand = cmd
	return key, err
}

// ResetViewStart includes the cell under the cursor. Keep each cell
// within the available width so it cannot scroll past the cursor.
func (t *promptTTY) fitCells(limit int) (int, bool) {
	need, changed := minEditWidth, false
	column := 0
	t.clipped = false
	// With joiners enabled, readline can stash the last tab in its private
	// pending string across commands. Keep staging inserts for this line
	// once a tab has appeared, even while no tab is visible in the buffer.
	t.hasTabs = t.hasTabs && moji.ZeroWidthJoinSequenceOk
	for i := range t.buffer.Buffer {
		cell := &t.buffer.Buffer[i]
		_, wasClipped := cell.Moji.(clippedMoji)
		m := originalMoji(cell.Moji)
		if tab, hasTab := cellTabs(m); hasTab {
			t.hasTabs = true
			if _, fitted := m.(fittedTab); !fitted {
				m = fittedTab{m, tab}
				cell.Moji = m
			}
			// Tabs advance to the next multiple of four display columns.
			if tab != nil {
				before := tab.Width()
				tab.SetPosition(int16(column % 4))
				changed = changed || tab.Width() != before
			}
		}
		width := int(m.Width())
		clip := limit > 0 && width > limit
		if clip != wasClipped {
			changed = true
			cell.Moji = m
			if clip {
				cell.Moji = clippedMoji{m}
			}
		}
		if clip {
			t.clipped = true
			column++
		} else {
			column += width
			need = max(need, width+int(readline.ScrollMargin))
		}
	}
	return need, changed
}

func (t *promptTTY) redraw() {
	b := t.buffer
	if b == nil { // readline skips OnAfterRender for a clipped initial line.
		return
	}
	resized := t.pendingWidth > 0
	if resized {
		// Measure the old cursor before changing any display widths.
		t.clearPrompt(t.pendingWidth)
		t.width, t.pendingWidth = t.pendingWidth, 0
	}
	// Between commands we can grow the view and move the prompt to its own row.
	need, changed := t.fitCells(t.cellLimit())
	if !resized {
		if !changed && need == t.minWidth {
			// Deleting the only visible cell can strand ViewStart at
			// the end of a nonempty line. Bring the suffix back into view.
			emptyView := b.ViewStart > 0 && b.ViewStart == len(b.Buffer)
			if t.oldPrefix != nil || emptyView || b.GetWidthBetween(b.ViewStart, b.Cursor) > b.ViewWidth() {
				b.RepaintAfterPrompt()
				b.Out.Flush()
			}
			return
		}
		t.clearPrompt(t.width)
	}
	t.minWidth = need
	wasWrapped := t.wrapped
	width := t.layout()
	if wasWrapped != t.wrapped {
		// Only RepaintAll updates readline's cached prompt column. Stage that
		// change off-screen at the old terminal width, with no text left of
		// the cursor, before resize resets ViewStart using the new width.
		out := b.Out
		b.Out = bufio.NewWriter(io.Discard)
		b.ViewStart = b.Cursor
		b.RepaintAll()
		b.Out = out
	}
	if t.wrapped {
		b.Out.WriteString(t.labelLine())
	}
	t.resize(width, t.pendingHeight)
	b.Out.Flush()
}

// A WSL process can share Windows Terminal's ConPTY. Don't infer reflow
// from WSL alone or from an inherited session inside another terminal.
func reflowsCursorLine() bool {
	return runtime.GOOS == "windows" ||
		(os.Getenv("WSL_DISTRO_NAME") != "" && os.Getenv("WT_SESSION") != "" &&
			os.Getenv("TMUX") == "" && os.Getenv("STY") == "" &&
			os.Getenv("SSH_TTY") == "" && os.Getenv("TERM_PROGRAM") != "vscode")
}

type reflowCell struct {
	width int
	raw   bool
}

// Snapshot values before an edit can replace cells or reposition tabs in place.
func cursorPrefix(b *readline.Buffer) []reflowCell {
	prefix := make([]reflowCell, b.Cursor-b.ViewStart)
	for i, cell := range b.Buffer[b.ViewStart:b.Cursor] {
		prefix[i] = renderedCell(cell.Moji)
	}
	return prefix
}

// ConPTY moves a double-width glyph to the next row intact, leaving a gap.
func (c reflowCell) advance(column, columns int) int {
	if c.raw && c.width == 2 && column%columns == columns-1 {
		column++
	}
	return column + c.width
}

func renderedCell(m readline.Moji) reflowCell {
	// A CJK locale can make readline count an ambiguous rune twice.
	// Only raw runes use terminal widths. Escapes, padding and fitted
	// tabs still occupy the number of columns printed by readline.
	if r, ok := m.(moji.RawCodePoint); ok {
		return reflowCell{widthCondition.RuneWidth(rune(r)), true}
	}
	return reflowCell{width: int(m.Width())}
}

func reflowText(s string, columns int) int {
	column := 0
	// Prompts are written verbatim, without readline's cell escapes.
	g := graphemes.FromString(s)
	for g.Next() {
		column = reflowCell{DisplayWidth(g.Value()), true}.advance(column, columns)
	}
	return column
}

// ConPTY reflows the old line before delivering a shrink. The cursor may
// land in the middle of that line, with old input both above and below it.
// On terminals that truncate instead, only the explicit label row is safe
// to move over. This scrolling editor owns the screen from the prompt down.
func (t *promptTTY) clearPrompt(next int) {
	up := 0
	var label string
	if t.searchWidth == 0 && t.wrapped {
		label = strings.TrimRight(StripANSI(t.labelLine()), " \r\n")
		if label != "" {
			up = 1
		}
	}
	if next > 0 && next < t.visibleWidth() && reflowsCursorLine() {
		cursor := 0
		if t.searchWidth == 0 && !t.wrapped {
			// GotoHead uses an absolute column. A combining mark can
			// leave padding between the printed prompt and that column.
			// Count only the extra gaps introduced by wide-glyph reflow.
			prompt := StripANSI(t.prompt)
			cursor = t.columns + reflowText(prompt, next) - DisplayWidth(prompt)
		} else if up > 0 {
			up += (reflowText(label, next) - 1) / next
		}
		prefix := t.oldPrefix
		if prefix == nil {
			prefix = cursorPrefix(t.buffer)
		}
		for _, cell := range prefix {
			cursor = cell.advance(cursor, next)
		}
		up += cursor / next
	}
	if up > 0 {
		fmt.Fprintf(t.out, "\x1b[%dA", up)
	}
	t.out.WriteString("\r\x1b[0J")
}
