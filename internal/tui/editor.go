package tui

import (
	"bufio"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/nyaosorg/go-readline-ny"
	"github.com/nyaosorg/go-readline-ny/keys"
	"github.com/nyaosorg/go-readline-ny/simplehistory"
	"github.com/nyaosorg/go-ttyadapter"
)

// ErrInterrupted is returned by a LineEditor when the user presses Ctrl+C while editing.
var ErrInterrupted = errors.New("tui: input interrupted")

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
}

// readlineHighlightMu guards go-readline-ny's global escape sequence registry
// during highlighted ReadLine calls so concurrent tests remain race-free.
var readlineHighlightMu sync.Mutex

// ReadlineEditor wraps github.com/nyaosorg/go-readline-ny behind LineEditor,
// providing CJK/IME width handling, Emacs editing keys, command history, and
// optional live JS syntax highlighting.
type ReadlineEditor struct {
	mu        sync.Mutex
	editor    *readline.Editor
	history   *simplehistory.Container
	aiHistory *simplehistory.Container
	colored   bool
}

// DefaultJSHighlights returns regex-based JS syntax highlight rules for go-readline-ny.
func DefaultJSHighlights(theme Theme) []readline.Highlight {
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
	ed := &readline.Editor{
		Writer:         cfg.Writer,
		Tty:            cfg.Tty,
		History:        hist,
		HistoryCycling: true,
	}
	if cfg.Color {
		theme := DefaultTheme(true)
		hl := cfg.Highlight
		if len(hl) == 0 {
			hl = DefaultJSHighlights(theme)
		}
		ed.Highlight = hl
		ed.ResetColor = theme.Reset
		ed.DefaultColor = ""
	}
	return &ReadlineEditor{
		editor:    ed,
		history:   hist,
		aiHistory: simplehistory.New(),
		colored:   cfg.Color,
	}
}

// ReadLine displays prompt and reads a line using go-readline-ny.
func (e *ReadlineEditor) ReadLine(ctx context.Context, prompt string) (string, error) {
	return e.readLine(ctx, prompt, "", false)
}

func (e *ReadlineEditor) readLine(ctx context.Context, prompt string, mode inputMode, first bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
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
	if input, ok := ctx.Value(lineInputKey{}).(*lineInput); ok {
		input.readline = e
		mode, first = input.mode, input.first
		if p := input.prompt; p != nil {
			if p.owner.promptGeneration.Load() != p {
				return "", errPromptSuperseded
			}
			e.editor.Init()
			tty := e.editor.Tty
			e.editor.Tty = promptKeys{Tty: tty, prompt: p, ctx: ctx}
			defer func() { e.editor.Tty = tty }()
		}
	}
	if mode == aiInput {
		// Keep raw questions out of executable JS history.
		highlight := e.editor.Highlight
		e.editor.History, e.editor.Highlight = e.aiHistory, nil
		defer func() {
			e.editor.History, e.editor.Highlight = e.history, highlight
		}()
	}
	toggle := false
	if mode != "" {
		// Ctrl+/ is commonly delivered as Ctrl+_ (0x1f), normally Undo.
		// Consume it without editing when any part of the input is nonempty.
		e.editor.BindKey(keys.CtrlUnderbar, readline.AnonymousCommand(func(_ context.Context, b *readline.Buffer) readline.Result {
			if !first || len(b.Buffer) != 0 {
				return readline.CONTINUE
			}
			toggle = true
			return readline.ENTER
		}))
		defer e.editor.BindKey(keys.CtrlUnderbar, nil)
	}

	e.editor.PromptWriter = func(w io.Writer) (int, error) {
		// go-readline reserves four columns for horizontal scrolling. On a
		// narrow terminal keep the label, and edit on a fresh line.
		if width, _, err := e.editor.Tty.Size(); err == nil && width > 0 && width < VisibleDisplayWidth(prompt)+8 {
			return io.WriteString(w, prompt+"\n")
		}
		return io.WriteString(w, prompt)
	}
	line, err := e.editor.ReadLine(ctx)
	if toggle && err == nil {
		return ".mode toggle", nil
	}
	if errors.Is(err, readline.CtrlC) {
		return "", ErrInterrupted
	}
	return line, err
}

// GetKey has no cancellation API. A physical read can outlive a question.
// The editor lock serializes both reads, including firstKey and line discard.
type promptKeys struct {
	ttyadapter.Tty
	prompt *inputPrompt
	ctx    context.Context
}

func (k promptKeys) GetKey() (string, error) {
	p := k.prompt
	if p.owner.promptGeneration.Load() != p {
		return "", errPromptSuperseded
	}
	if key := p.firstKey; key != "" {
		p.firstKey = ""
		return key, nil
	}
	key, err := k.Tty.GetKey()
	if next := p.owner.promptGeneration.Load(); next != p {
		if err == nil {
			if k.ctx.Err() != nil && p.turn != nil && p.turn == next.turn &&
				p.replyReady.Load() && next.replyReady.Load() {
				next.firstKey = key
			} else {
				k.discardReply(key)
			}
		}
		return "", errPromptSuperseded
	}
	if err == nil && k.ctx.Err() != nil && key != keys.CtrlC {
		k.discardReply(key)
		return "", k.ctx.Err()
	}
	return key, err
}

// A reply belongs to the prompt that began reading it. Do not let a
// buffered suffix and Enter turn into a confirmation or executable JS.
// Ctrl+/ and Ctrl+C are standalone actions at the start of a fresh input.
func (k promptKeys) discardReply(key string) {
	if key == keys.CtrlUnderbar {
		return
	}
	for key != keys.Enter && key != keys.CtrlC && key != keys.CtrlD {
		next, err := k.Tty.GetKey()
		if err != nil {
			return
		}
		key = next
	}
	// A physical Ctrl+C belongs to the live execution, even when it
	// ends a discarded reply. Never forward the reply to a confirmation.
	p := k.prompt
	if key == keys.CtrlC && k.ctx.Err() != nil && p.turn != nil {
		if next := p.owner.promptGeneration.Load(); next == p {
			p.owner.interrupts.softInterruptTurn(p.turn)
		} else if next.turn == p.turn {
			next.firstKey = keys.CtrlC
		}
	}
}

// AddHistory appends entry to the interactive history list.
func (e *ReadlineEditor) AddHistory(entry string) {
	e.addHistory(entry, jsInput)
}

func (e *ReadlineEditor) addHistory(entry string, mode inputMode) {
	if strings.TrimSpace(entry) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if mode == aiInput {
		e.aiHistory.Add(entry)
	} else {
		e.history.Add(entry)
	}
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
