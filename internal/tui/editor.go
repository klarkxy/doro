package tui

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/simplehistory"
	"github.com/nyaosorg/go-ttyadapter"
	"golang.org/x/term"

	"github.com/klarkxy/doro/internal/catalog"
	"github.com/klarkxy/doro/internal/console"
)

// ErrInterrupted is returned by a LineEditor when the user presses Ctrl+C while editing.
var ErrInterrupted = console.ErrInterrupted

// LineEditor abstracts interactive line reading behind a narrow interface so
// the TUI can use go-readline-ny on real terminals and an io.Reader fallback
// on non-TTY streams and unit tests.
type LineEditor interface {
	// ReadLine displays prompt and reads a single logical line (without trailing newline).
	// Returns ErrInterrupted on Ctrl+C and io.EOF on Ctrl+D / stream end.
	ReadLine(ctx context.Context, prompt string) (string, error)
	// AddHistory records a completed submission in interactive history.
	AddHistory(entry string)
	// Close releases any underlying terminal or background reader resources.
	Close() error
}

// ReadlineConfig configures the go-readline-ny based interactive LineEditor.
type ReadlineConfig struct {
	// Writer receives prompt and interactive line-editing output (defaults to os.Stdout in go-readline-ny).
	Writer io.Writer
	// Tty optionally overrides the terminal adapter (e.g., auto.Pilot in tests).
	// When nil, go-readline-ny uses its platform default (fav.Tty / tty10pe).
	Tty ttyadapter.Tty
	// Color enables live JS syntax highlighting during editing.
	Color bool
	// Highlight optionally overrides the syntax highlight rules when Color is true.
	Highlight []readline.Highlight
	// Completer optionally supplies a static capability-scoped Completer for Tab completion.
	Completer *Completer
	// CompleterProvider optionally builds/returns the current Completer dynamically on Tab
	// so mount changes, resets, and cold wakes are reflected immediately.
	CompleterProvider func() *Completer
}

// readlineHighlightMu guards go-readline-ny's global escape sequence registry
// during highlighted ReadLine calls so concurrent tests remain race-free.
var readlineHighlightMu sync.Mutex

// ReadlineEditor wraps github.com/nyaosorg/go-readline-ny behind LineEditor,
// providing CJK/IME width handling, Emacs editing keys, command history, and
// optional live JS syntax highlighting.
type ReadlineEditor struct {
	mu          sync.Mutex
	readSem     chan struct{} // 1-buffered semaphore for context-cancelable terminal read ownership
	editor      *readline.Editor
	history     *simplehistory.Container
	aiHistory   *simplehistory.Container
	aiHistories map[string]*simplehistory.Container
	colored     bool

	// activeMu guards activePrompt independently of mu so concurrent scrollback
	// output can clear and repaint an in-progress draft while ReadLine waits.
	activeMu     sync.Mutex
	activePrompt *promptTTY

	// A retry may expire before taking mu. Keep the in-flight key with
	// the editor so a later reader cannot inherit just the buffered tail.
	pending *pendingKey

	// Unread keys peeked while checking for split bracketed-paste prefixes
	// across editLine boundaries (guarded by mu).
	unread []string

	// Capability-scoped Tab completion provider and active cycling state.
	completerMu       sync.RWMutex
	completer         *Completer
	completerProvider func() *Completer
	allowTabComplete  bool
	tabState          tabCompletionState
}

type tabCompletionState struct {
	line      string
	cursor    int
	startCell int
	matches   []catalog.CompletionCandidate
	index     int
}

type pendingKey struct {
	prompt *inputPrompt
	key    string
}

// DefaultJSHighlights returns regex-based JS syntax highlight rules for go-readline-ny.
func DefaultJSHighlights(theme console.Theme) []readline.Highlight {
	if !theme.Enabled {
		return nil
	}
	return []readline.Highlight{
		{Pattern: regexp.MustCompile(`\b(?:async|await|break|case|catch|class|const|continue|default|delete|do|else|export|extends|finally|for|function|if|import|in|instanceof|let|new|of|return|static|super|switch|this|throw|try|typeof|var|void|while|yield)\b`), Sequence: theme.Keyword},
		{Pattern: regexp.MustCompile(`\b(?:true|false|null|undefined|NaN|Infinity)\b|\b[0-9]+(?:\.[0-9]+)?\b`), Sequence: theme.Number},
		{Pattern: regexp.MustCompile(`'(?:\\.|[^'\\])*'|"(?:\\.|[^"\\])*"|` + "`(?:\\\\.|[^`\\\\])*`"), Sequence: theme.String},
		{Pattern: regexp.MustCompile(`//.*$|/\*[\s\S]*?\*/`), Sequence: theme.CommentUser},
	}
}

// NewReadlineEditor constructs an interactive LineEditor backed by go-readline-ny.
func NewReadlineEditor(cfg ReadlineConfig) *ReadlineEditor {
	hist := simplehistory.New()
	tty := wrapPeekableTty(cfg.Tty)
	if tty == nil {
		tty = newStandardTty()
	}
	ed := &readline.Editor{
		Writer:         cfg.Writer,
		Tty:            tty,
		History:        hist,
		HistoryCycling: true,
	}
	bindWordCommands(ed)
	ed.BindKey(keys.CtrlR, searchBackward)
	if cfg.Color {
		theme := console.DefaultTheme(true)
		hl := cfg.Highlight
		if len(hl) == 0 {
			hl = DefaultJSHighlights(theme)
		}
		ed.Highlight = hl
		ed.ResetColor = theme.Reset
		ed.DefaultColor = ""
	}
	defaultAIHist := simplehistory.New()
	return &ReadlineEditor{
		readSem:           make(chan struct{}, 1),
		editor:            ed,
		history:           hist,
		aiHistory:         defaultAIHist,
		aiHistories:       map[string]*simplehistory.Container{console.DefaultAgentRecipient: defaultAIHist},
		colored:           cfg.Color,
		completer:         cfg.Completer,
		completerProvider: cfg.CompleterProvider,
	}
}

func (e *ReadlineEditor) aiHistoryForLocked(recipient string) *simplehistory.Container {
	name := console.NormalizeRecipient(recipient)
	if e.aiHistories == nil {
		e.aiHistories = make(map[string]*simplehistory.Container)
	}
	if name == console.DefaultAgentRecipient && e.aiHistory != nil {
		e.aiHistories[name] = e.aiHistory
		return e.aiHistory
	}
	if h, ok := e.aiHistories[name]; ok && h != nil {
		return h
	}
	h := simplehistory.New()
	e.aiHistories[name] = h
	if name == console.DefaultAgentRecipient {
		e.aiHistory = h
	}
	return h
}

// SetCompleter updates the static fallback Completer used for Tab completion.
func (e *ReadlineEditor) SetCompleter(c *Completer) {
	if e == nil {
		return
	}
	e.completerMu.Lock()
	e.completer = c
	e.completerMu.Unlock()
}

// SetCompleterProvider updates the dynamic Completer provider invoked on Tab.
func (e *ReadlineEditor) SetCompleterProvider(fn func() *Completer) {
	if e == nil {
		return
	}
	e.completerMu.Lock()
	e.completerProvider = fn
	e.completerMu.Unlock()
}

func (e *ReadlineEditor) hasCompleter() bool {
	if e == nil {
		return false
	}
	e.completerMu.RLock()
	has := e.completerProvider != nil || e.completer != nil
	e.completerMu.RUnlock()
	return has
}

func (e *ReadlineEditor) activeCompleter() *Completer {
	if e == nil {
		return nil
	}
	e.completerMu.RLock()
	provider := e.completerProvider
	static := e.completer
	e.completerMu.RUnlock()
	if provider != nil {
		return provider()
	}
	return static
}

func (e *ReadlineEditor) completeCapability(_ context.Context, b *readline.Buffer) readline.Result {
	if !e.allowTabComplete {
		return readline.CONTINUE
	}
	line := b.String()
	cursorCell := b.Cursor
	if len(e.tabState.matches) > 1 && e.tabState.line == line && e.tabState.cursor == cursorCell {
		e.tabState.index = (e.tabState.index + 1) % len(e.tabState.matches)
		replaceCompletionRange(b, e.tabState.startCell, e.tabState.matches[e.tabState.index].Label)
		e.tabState.line = b.String()
		e.tabState.cursor = b.Cursor
		return readline.CONTINUE
	}
	e.tabState = tabCompletionState{}

	comp := e.activeCompleter()
	if comp == nil {
		return readline.CONTINUE
	}
	prefix := b.SubString(0, b.Cursor)
	cursorByte := len(prefix)
	startByte, matches := comp.CompleteInput(line, cursorByte)
	if len(matches) == 0 {
		return readline.CONTINUE
	}
	startCell, aligned := byteOffsetToCellExact(b, startByte)
	if !aligned {
		// startByte fell inside a multi-rune cell (e.g. ZWJ sequence); align to
		// the enclosing cell boundary only if that whole-cell token still matches,
		// otherwise abort completion rather than appending after the token.
		if startCell < 0 || startCell >= b.Cursor {
			return readline.CONTINUE
		}
		cellToken := b.SubString(startCell, b.Cursor)
		matches = comp.Complete(cellToken)
		if len(matches) == 0 {
			return readline.CONTINUE
		}
		token := cellToken
		if len(matches) == 1 {
			replaceCompletionRange(b, startCell, matches[0].Label)
			return readline.CONTINUE
		}
		lcp := longestCommonCompletionPrefix(matches)
		if len(lcp) > len(token) && strings.HasPrefix(strings.ToLower(lcp), strings.ToLower(token)) {
			replaceCompletionRange(b, startCell, lcp)
			return readline.CONTINUE
		}
		idx := 0
		if strings.EqualFold(matches[0].Label, token) {
			idx = 1
		}
		replaceCompletionRange(b, startCell, matches[idx].Label)
		e.tabState = tabCompletionState{
			line:      b.String(),
			cursor:    b.Cursor,
			startCell: startCell,
			matches:   matches,
			index:     idx,
		}
		return readline.CONTINUE
	}
	token := line[startByte:cursorByte]

	if len(matches) == 1 {
		replaceCompletionRange(b, startCell, matches[0].Label)
		return readline.CONTINUE
	}

	lcp := longestCommonCompletionPrefix(matches)
	if len(lcp) > len(token) && strings.HasPrefix(strings.ToLower(lcp), strings.ToLower(token)) {
		replaceCompletionRange(b, startCell, lcp)
		return readline.CONTINUE
	}

	idx := 0
	if strings.EqualFold(matches[0].Label, token) {
		idx = 1
	}
	replaceCompletionRange(b, startCell, matches[idx].Label)
	e.tabState = tabCompletionState{
		line:      b.String(),
		cursor:    b.Cursor,
		startCell: startCell,
		matches:   matches,
		index:     idx,
	}
	return readline.CONTINUE
}

func byteOffsetToCellExact(b *readline.Buffer, targetByte int) (int, bool) {
	if targetByte <= 0 {
		return 0, targetByte == 0
	}
	acc := 0
	for i := 0; i < b.Cursor && i < len(b.Buffer); i++ {
		if acc == targetByte {
			return i, true
		}
		cellLen := len(b.SubString(i, i+1))
		if targetByte < acc+cellLen {
			return i, false
		}
		acc += cellLen
	}
	if acc == targetByte {
		return b.Cursor, true
	}
	return b.Cursor, false
}

func replaceCompletionRange(b *readline.Buffer, startCell int, replacement string) {
	if tty, ok := b.Tty.(*promptTTY); ok && tty.hasTabs {
		tty.stageEdit()
	}
	if startCell >= b.Cursor {
		b.InsertAndRepaint(replacement)
		return
	}
	b.ReplaceAndRepaint(startCell, replacement)
}

func (e *ReadlineEditor) acquireTerminal(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if e.readSem == nil {
		e.mu.Lock()
		if e.readSem == nil {
			e.readSem = make(chan struct{}, 1)
		}
		e.mu.Unlock()
	}
	select {
	case e.readSem <- struct{}{}:
		return nil
	default:
	}
	select {
	case e.readSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *ReadlineEditor) releaseTerminal() {
	if e != nil && e.readSem != nil {
		<-e.readSem
	}
}

// ReadLine displays prompt and reads a line using go-readline-ny.
func (e *ReadlineEditor) ReadLine(ctx context.Context, prompt string) (string, error) {
	return e.readLine(ctx, prompt, "", false)
}

func (e *ReadlineEditor) readLine(ctx context.Context, prompt string, mode inputMode, first bool) (string, error) {
	if err := e.acquireTerminal(ctx); err != nil {
		return "", err
	}
	defer e.releaseTerminal()

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.colored {
		readlineHighlightMu.Lock()
		defer readlineHighlightMu.Unlock()
	}

	// A detached prompt may have been waiting for the previous editor read.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	input, _ := ctx.Value(lineInputKey{}).(*lineInput)
	if input == nil {
		input = &lineInput{mode: mode, first: first}
	}
	if p := input.prompt; p != nil && p.owner.promptGeneration.Load() != p {
		return "", errPromptSuperseded
	}
	if old := e.pending; old != nil && old.prompt != input.prompt {
		// Finish an abandoned retry with its own mode and bindings. Its
		// contents never reach the current prompt or either history.
		_, err := e.editLine(ctx, "", &lineInput{prompt: old.prompt, mode: old.prompt.mode, first: true})
		if e.pending != nil {
			return "", err // Could not open the terminal to consume the key.
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	if p := input.prompt; p != nil && p.owner.promptGeneration.Load() != p {
		return "", errPromptSuperseded
	}
	return e.editLine(ctx, prompt, input)
}

// editLine runs with the editor lock held.
func (e *ReadlineEditor) editLine(ctx context.Context, prompt string, input *lineInput) (string, error) {
	mode, first := input.mode, input.first
	e.allowTabComplete = !input.confirm && !input.noHistory && mode != aiInput && e.hasCompleter()
	e.tabState = tabCompletionState{}
	if e.allowTabComplete {
		e.editor.BindKey(keys.CtrlI, &readline.GoCommand{Name: "CAPABILITY_COMPLETE", Func: e.completeCapability})
		defer e.editor.BindKey(keys.CtrlI, nil)
	}
	defer func() {
		e.allowTabComplete = false
		e.tabState = tabCompletionState{}
	}()
	if input.prompt != nil || mode != "" || input.confirm {
		input.readline = e
		defer installPromptKeys(ctx, e.editor, input)()
	}
	if input.confirm || input.noHistory {
		// Confirmation and Deep View form prompts never expose or mutate JS/AI
		// history and disable JS syntax highlighting.
		origHistory := e.editor.History
		origHighlight := e.editor.Highlight
		e.editor.History = nil
		e.editor.Highlight = nil
		defer func() {
			e.editor.History = origHistory
			e.editor.Highlight = origHighlight
		}()
	} else if mode == aiInput {
		// Keep raw questions out of executable JS history, separated per recipient.
		highlight := e.editor.Highlight
		e.editor.History, e.editor.Highlight = e.aiHistoryForLocked(input.recipient), nil
		defer func() {
			e.editor.History, e.editor.Highlight = e.history, highlight
		}()
	}

	origDefault, origCursor := e.editor.Default, e.editor.Cursor
	if first && input.prefill != "" && !input.confirm {
		e.editor.Default = input.prefill
		if input.prefillCursor >= 0 {
			e.editor.Cursor = input.prefillCursor
		} else {
			e.editor.Cursor = len(readline.StringToMoji(input.prefill))
		}
		input.prefill = ""
		input.prefillCursor = -1
	}
	defer func() {
		e.editor.Default, e.editor.Cursor = origDefault, origCursor
	}()

	escaped := false
	if input.confirm {
		e.editor.BindKey(keys.Escape, readline.AnonymousCommand(func(_ context.Context, _ *readline.Buffer) readline.Result {
			escaped = true
			return readline.ENTER
		}))
		defer e.editor.BindKey(keys.Escape, nil)
	}

	toggle := false
	if mode != "" && !input.confirm {
		// Ctrl+/ is commonly delivered as Ctrl+_ (0x1f), normally Undo.
		// On a live top-level TUI prompt, save any in-progress draft+cursor and
		// switch mode without submitting. On continuation lines, raw readInput,
		// or superseded prompts draining stale keys, consume without switching.
		e.editor.BindKey(keys.CtrlUnderbar, readline.AnonymousCommand(func(_ context.Context, b *readline.Buffer) readline.Result {
			if !first {
				return readline.CONTINUE
			}
			if len(b.Buffer) != 0 {
				if !input.preserveDraftOnToggle {
					return readline.CONTINUE
				}
				if input.prompt != nil && input.prompt.owner.promptGeneration.Load() != input.prompt {
					return readline.CONTINUE
				}
				input.capturedDraft = b.String()
				input.capturedCursor = b.Cursor
			}
			input.switchedByToggle = true
			toggle = true
			return readline.ENTER
		}))
		defer e.editor.BindKey(keys.CtrlUnderbar, nil)
	}

	var lastPrompt *promptTTY
	line, err := readWithPromptAttached(ctx, e.editor, prompt, func(pt *promptTTY) {
		if pt != nil {
			lastPrompt = pt
		}
		e.setActivePrompt(pt)
	})
	if escaped && err == nil {
		return "", errConfirmationEscaped
	}
	if toggle && err == nil {
		input.literal = false
		return ".mode toggle", nil
	}
	if err == nil && first && lastPrompt != nil && lastPrompt.lastCursor >= 0 {
		input.capturedCursor = lastPrompt.lastCursor
	}
	if errors.Is(err, readline.CtrlC) {
		return "", ErrInterrupted
	}
	return line, err
}

// The Linux adapter makes /dev/tty raw for each read, then restores it
// while readline paints. In that gap the kernel can consume Backspace or
// turn Enter into a newline. Keep the same terminal raw for the whole line.
func readRawLine(ctx context.Context, ed *readline.Editor) (line string, err error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", err
	}
	defer tty.Close()
	fd := int(tty.Fd())
	state, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer func() {
		if restoreErr := term.Restore(fd, state); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		}
	}()
	if ed.LineFeedWriter == nil {
		// Raw output disables the terminal's automatic LF to CRLF mapping.
		ed.LineFeedWriter = func(_ readline.Result, w io.Writer) (int, error) {
			return io.WriteString(w, "\r\n")
		}
		defer func() { ed.LineFeedWriter = nil }()
	}
	return ed.ReadLine(ctx)
}

// GetKey has no cancellation API. A physical read can outlive a question.
// The editor lock serializes both reads, including key handoff and line discard.
type promptKeys struct {
	ttyadapter.Tty
	input *lineInput
	ctx   context.Context

	started  bool
	draining bool
	unread   []string
}

func (k *promptKeys) popUnread() (string, bool) {
	if k.input != nil && k.input.readline != nil {
		if len(k.input.readline.unread) > 0 {
			key := k.input.readline.unread[0]
			k.input.readline.unread = k.input.readline.unread[1:]
			return key, true
		}
		return "", false
	}
	if len(k.unread) > 0 {
		key := k.unread[0]
		k.unread = k.unread[1:]
		return key, true
	}
	return "", false
}

func (k *promptKeys) pushUnread(keysToKeep []string) {
	if len(keysToKeep) == 0 {
		return
	}
	if k.input != nil && k.input.readline != nil {
		k.input.readline.unread = append(k.input.readline.unread, keysToKeep...)
		return
	}
	k.unread = append(k.unread, keysToKeep...)
}

func (k *promptKeys) nextTerminalKey() (string, error) {
	if key, ok := k.popUnread(); ok {
		return key, nil
	}
	allowStandaloneEsc := k.input != nil && k.input.confirm
	key, unread, err := readTerminalKeyWithUnread(k.Tty, allowStandaloneEsc)
	k.pushUnread(unread)
	return key, err
}

func (k *promptKeys) readKey() (string, error) {
	p := k.input.prompt
	if p == nil {
		return k.nextTerminalKey()
	}
	ed := k.input.readline
	if pending := ed.pending; pending != nil {
		if pending.prompt != p {
			return "", errPromptSuperseded
		}
		ed.pending = nil
		k.started = true
		return pending.key, nil
	}
	if p.owner.promptGeneration.Load() != p {
		if !k.started {
			return "", errPromptSuperseded
		}
		// The adapter may still hold the suffix of a partially edited
		// line. It survives a close and reopen of the terminal.
		k.draining = true
	}
	k.started = true
	if p.interrupted.Load() {
		return "", ErrInterrupted
	}
	key, err := k.nextTerminalKey()
	next := p.owner.promptGeneration.Load()
	if err != nil || (next == p && k.ctx.Err() == nil) {
		return key, err
	}
	if next != nil && (k.draining || k.ctx.Err() != nil) && p.turn != nil && p.turn == next.turn {
		if key == keys.CtrlC {
			// The retry may itself have expired while waiting for the lock.
			// Never rely on another readline to deliver a turn interrupt.
			next.interrupted.Store(true)
			p.owner.interrupts.softInterruptTurn(p.turn)
			return "", ErrInterrupted
		}
		if next != p && !k.draining && p.replyReady.Load() && next.reply &&
			(key == keys.CtrlUnderbar || next.replyReady.Load()) {
			select {
			case <-next.done:
				// Even a published retry can expire before the first key.
			default:
				ed.pending = &pendingKey{prompt: next, key: key}
				return "", errPromptSuperseded
			}
		}
	}
	// Keep this readline in charge until it finishes the old line. Only
	// it knows whether Ctrl+D deletes a character or ends input, and
	// whether Ctrl+/ toggles or is ignored. promptErrorLocked rejects
	// the entire result before it can change history, mode or permission.
	k.draining = true
	return key, nil
}

// AddHistory appends entry to the interactive history list.
func (e *ReadlineEditor) AddHistory(entry string) {
	e.addHistory(entry, jsInput)
}

func (e *ReadlineEditor) addHistory(entry string, mode inputMode) {
	e.addHistoryFor(entry, mode, console.DefaultAgentRecipient)
}

func (e *ReadlineEditor) addHistoryFor(entry string, mode inputMode, recipient string) {
	if strings.TrimSpace(entry) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if mode == aiInput {
		e.aiHistoryForLocked(recipient).Add(entry)
	} else {
		e.history.Add(entry)
	}
}

// AIHistory returns the isolated AI question history for recipient (defaults to "doro").
func (e *ReadlineEditor) AIHistory(recipient string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.aiHistoryForLocked(recipient)
	n := h.Len()
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = h.At(i)
	}
	return out
}

// History returns the JS history. AI recall is isolated from executable input.
func (e *ReadlineEditor) History() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := e.history.Len()
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = e.history.At(i)
	}
	return out
}

// Close closes the underlying tty adapter if open.
func (e *ReadlineEditor) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.editor != nil && e.editor.Tty != nil && e.editor.Tty.IsOpen() {
		return e.editor.Tty.Close()
	}
	return nil
}

type readerLine struct {
	text string
	err  error
}

// ReaderEditor is a pure io.Reader LineEditor fallback used for non-TTY stdin,
// output redirection, plain mode, and unit tests.
type ReaderEditor struct {
	w           io.Writer
	showPrompt  bool
	interruptCh <-chan struct{}
	lineCh      chan readerLine
	doneCh      chan struct{}
	closeOnce   sync.Once

	histMu  sync.Mutex
	history []string
}

// NewReaderEditor creates a LineEditor backed by r. When showPrompt is true,
// prompts are written to w before waiting for each line.
func NewReaderEditor(r io.Reader, w io.Writer, showPrompt bool, interruptCh <-chan struct{}) *ReaderEditor {
	if r == nil {
		r = strings.NewReader("")
	}
	if w == nil {
		w = io.Discard
	}
	re := &ReaderEditor{
		w:           w,
		showPrompt:  showPrompt,
		interruptCh: interruptCh,
		lineCh:      make(chan readerLine),
		doneCh:      make(chan struct{}),
	}
	go re.readLoop(r)
	return re
}

func (re *ReaderEditor) readLoop(r io.Reader) {
	defer close(re.lineCh)
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 || err == nil {
			line = strings.TrimSuffix(line, "\n")
			line = strings.TrimSuffix(line, "\r")
			select {
			case re.lineCh <- readerLine{text: line}:
			case <-re.doneCh:
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				select {
				case re.lineCh <- readerLine{err: err}:
				case <-re.doneCh:
					return
				}
			}
			return
		}
	}
}

// ReadLine writes prompt (if ShowPrompt is enabled) and reads the next line.
// Returns io.EOF immediately if Close has been called.
func (re *ReaderEditor) ReadLine(ctx context.Context, prompt string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	select {
	case <-re.doneCh:
		return "", io.EOF
	default:
	}
	if re.showPrompt && prompt != "" {
		if _, err := io.WriteString(re.w, prompt); err != nil {
			return "", err
		}
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-re.doneCh:
		return "", io.EOF
	case _, ok := <-re.interruptCh:
		if !ok {
			re.interruptCh = nil
			// Fall through to read from lineCh if interruptCh was closed.
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-re.doneCh:
				return "", io.EOF
			case item, open := <-re.lineCh:
				if !open {
					return "", io.EOF
				}
				return item.text, item.err
			}
		}
		return "", ErrInterrupted
	case item, ok := <-re.lineCh:
		if !ok {
			return "", io.EOF
		}
		return item.text, item.err
	}
}

// AddHistory records entry in memory.
func (re *ReaderEditor) AddHistory(entry string) {
	if strings.TrimSpace(entry) == "" {
		return
	}
	re.histMu.Lock()
	re.history = append(re.history, entry)
	re.histMu.Unlock()
}

// History returns a copy of recorded history entries.
func (re *ReaderEditor) History() []string {
	re.histMu.Lock()
	defer re.histMu.Unlock()
	out := make([]string, len(re.history))
	copy(out, re.history)
	return out
}

// Close signals the background reader loop to stop and immediately unblocks
// any pending ReadLine call with io.EOF. Note that an in-flight blocking Read
// on the underlying io.Reader cannot be preempted unless the caller closes it.
func (re *ReaderEditor) Close() error {
	re.closeOnce.Do(func() {
		close(re.doneCh)
	})
	return nil
}

// ReadMultiline reads one complete logical submission using ed.
// The first line uses primaryPrompt (`user › `); if the accumulated buffer is
// incomplete JS (or uses a trailing `\` continuation), subsequent lines are read
// with contPrompt (`     · `) until complete.
//
// Comment-only lines (`// ...`) and complete block comments (`/* ... */`)
// submit immediately for `doro.ask` sugar.
// Pressing Ctrl+C mid-multiline clears the buffered input and returns ErrInterrupted.
func ReadMultiline(ctx context.Context, ed LineEditor, primaryPrompt, contPrompt string) (string, error) {
	text, _, err := inputMode("").readInput(ctx, ed, primaryPrompt, contPrompt)
	return text, err
}
