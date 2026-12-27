package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
)

// The zero value keeps stream input and confirmation prompts on the original JS
// path, without interpreting editor commands or changing key bindings.
type inputMode string

const (
	jsInput inputMode = "JS"
	aiInput inputMode = "AI"
)

func (m inputMode) command(line string) inputMode {
	if m == "" {
		return ""
	}
	switch strings.Trim(line, " \t") {
	case ".mode js":
		return jsInput
	case ".mode ai":
		return aiInput
	case ".mode toggle":
		if m == aiInput {
			return jsInput
		}
		return aiInput
	}
	return ""
}

// All four JS line terminators must start a new comment, even in a single
// pasted string. A line comment cannot be closed by a literal */ in prose.
var commentBreaks = strings.NewReplacer(
	"\r\n", "\n// ", "\r", "\n// ", "\n", "\n// ",
	"\u2028", "\n// ", "\u2029", "\n// ",
)

func (m inputMode) prepare(text string) (string, InputClassification) {
	if m != aiInput {
		return text, ClassifyInput(text)
	}
	if strings.TrimSpace(text) == "" {
		return "", InputClassification{Kind: InputEmpty}
	}
	// Pass through the original question. ClassifyInput intentionally trims
	// ordinary JS comments and drops blank lines.
	return "// " + commentBreaks.Replace(text), InputClassification{
		Kind:        InputCommentOnly,
		CommentText: text,
	}
}

// Pass editing options through ReadLine so a decorator that exposes only
// LineEditor still uses the right history and key bindings. The underlying
// readline registers its AI history sink during this synchronous read.
type lineInputKey struct{}

type lineInput struct {
	prompt   *inputPrompt
	mode     inputMode
	first    bool
	literal  bool // Pasted or recalled text must not become a mode command.
	readline *ReadlineEditor
}

// readInput returns either one complete submission or a mode change. Mode
// commands are recognized only on the first line and never enter history.
func (m inputMode) readInput(ctx context.Context, ed LineEditor, primary, cont string) (text string, switchTo inputMode, err error) {
	input := lineInput{mode: m}
	text, switchTo, err = input.collect(ctx, ed, primary, cont)
	if err == nil && ctx.Err() == nil {
		input.remember(ed, text)
	}
	return
}

func (input *lineInput) collect(ctx context.Context, ed LineEditor, primary, cont string) (text string, switchTo inputMode, err error) {
	m := input.mode
	if m != "" || input.prompt != nil {
		ctx = context.WithValue(ctx, lineInputKey{}, input)
	}
	var buf strings.Builder
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		prompt := primary
		if !first {
			prompt = cont
		}

		input.first, input.literal = first, false
		line, err := ed.ReadLine(ctx, prompt)
		if err != nil {
			if errors.Is(err, io.EOF) && !first && strings.TrimSpace(buf.String()) != "" {
				break
			}
			return "", "", err
		}
		if first {
			if next := m.command(line); !input.literal && next != "" {
				return "", next, nil
			}
			if strings.TrimSpace(line) == "" {
				return "", "", nil
			}
		} else {
			buf.WriteByte('\n')
		}
		stripped, explicit := StripTrailingLineContinuation(line)
		buf.WriteString(stripped)
		if !explicit && (m == aiInput || !IsIncompleteJS(buf.String())) {
			break
		}
	}

	return buf.String(), "", nil
}

func (input *lineInput) remember(ed LineEditor, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	if input.mode == aiInput {
		if input.readline != nil {
			input.readline.addHistory(text, aiInput)
		}
		return
	}
	ed.AddHistory(text)
}

// Supersession cancels one read, not the window's root context.
var errPromptSuperseded = fmt.Errorf("tui: prompt superseded: %w", context.Canceled)

// Each new prompt has a distinct identity. Readline checks it atomically
// while holding the editor lock, since history takes inputMu before that lock.
type inputPrompt struct {
	owner *TUI
	mode  inputMode
	turn  <-chan struct{}

	// A retry can receive Ctrl+/ while its question is being printed.
	// Only after announcement may it inherit a text key.
	reply      bool
	done       <-chan struct{}
	replyReady atomic.Bool

	// A physical interrupt cancels its turn immediately. This flag lets
	// the current prompt report it even if cancellation ends the read.
	interrupted atomic.Bool
}

func (t *TUI) beginPrompt(ctx context.Context, reply bool) (*inputPrompt, error) {
	t.inputMu.Lock()
	defer t.inputMu.Unlock()
	// BorrowFloor can detach a callback before it reaches the editor.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := &inputPrompt{owner: t, mode: t.inputMode, turn: t.interrupts.currentTurn(), reply: reply, done: ctx.Done()}
	t.promptGeneration.Store(p)
	return p, nil
}

// Called under inputMu before applying a read to history, mode or the turn.
// An expired tool can still own the terminal while its Agent turn is live.
func (t *TUI) promptErrorLocked(ctx context.Context, p *inputPrompt, err error) error {
	if t.promptGeneration.Load() != p {
		return errPromptSuperseded
	}
	if p.interrupted.Load() {
		err = ErrInterrupted
	}
	if errors.Is(err, ErrInterrupted) && p.turn != nil {
		if t.interrupts.softInterruptTurn(p.turn) != InterruptSoft {
			return errPromptSuperseded
		}
		// The window also needs ErrInterrupted to unwind the borrowed stack.
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (t *TUI) readSubmission(ctx context.Context, depth int) (string, InputClassification, error) {
	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", InputClassification{}, err
	}
	return t.readPrompt(ctx, p, depth)
}

// readPrompt is shared by the top-level prompt and user.ask replies.
func (t *TUI) readPrompt(ctx context.Context, p *inputPrompt, depth int) (string, InputClassification, error) {
	for {
		label := t.actor
		if p.mode != "" {
			label += " [" + string(p.mode) + "]"
		}
		theme, _, _, _, _, _, _ := t.renderer.snapshot()
		primary := FormatPromptForRole(label, depth, true, theme)
		cont := FormatContPrompt(label, depth, theme)
		input := lineInput{mode: p.mode, prompt: p}
		text, next, err := input.collect(ctx, t.editor, primary, cont)
		code, cls := p.mode.prepare(text)

		t.inputMu.Lock()
		if err := t.promptErrorLocked(ctx, p, err); err != nil {
			t.inputMu.Unlock()
			return "", InputClassification{}, err
		}
		switch {
		case next == "":
			input.remember(t.editor, text)
			t.inputMu.Unlock()
			if p.mode == aiInput && cls.Kind == InputEmpty {
				continue
			}
			return code, cls, nil
		case next == aiInput && !t.cfg.HasModel:
			t.inputMu.Unlock()
			if err := t.consumer.Consume(WindowEvent{
				Type:       EventSystemNotice,
				FloorDepth: depth,
				Notice:     "未配置模型，无法切换到 AI。当前仍为 JS 模式。",
			}); err != nil {
				return "", InputClassification{}, err
			}
		default:
			t.inputMode, p.mode = next, next
			t.inputMu.Unlock()
		}
	}
}
