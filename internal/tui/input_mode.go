package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"github.com/klarkxy/doro/internal/console"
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

func (m inputMode) prepare(text string) (string, console.InputClassification) {
	return console.PrepareInput(text, m == aiInput)
}

// Pass editing options through ReadLine so a decorator that exposes only
// LineEditor still uses the right history and key bindings. The underlying
// readline registers its AI history sink during this synchronous read.
type lineInputKey struct{}

type dotCommandKind uint8

const (
	dotCmdNone dotCommandKind = iota
	dotCmdMode
	dotCmdDiff
	dotCmdUndo
)

type dotCommand struct {
	kind   dotCommandKind
	mode   inputMode
	target string
}

func (m inputMode) parseDotCommand(depth int, line string) dotCommand {
	if m == "" {
		return dotCommand{}
	}
	if next := m.command(line); next != "" {
		return dotCommand{kind: dotCmdMode, mode: next}
	}
	if depth != 0 {
		return dotCommand{}
	}
	trimmed := strings.Trim(line, " \t")
	switch {
	case trimmed == ".diff":
		return dotCommand{kind: dotCmdDiff}
	case strings.HasPrefix(trimmed, ".diff "), strings.HasPrefix(trimmed, ".diff\t"):
		return dotCommand{kind: dotCmdDiff, target: strings.TrimSpace(trimmed[len(".diff"):])}
	case trimmed == ".undo":
		return dotCommand{kind: dotCmdUndo}
	case strings.HasPrefix(trimmed, ".undo "), strings.HasPrefix(trimmed, ".undo\t"):
		return dotCommand{kind: dotCmdUndo, target: strings.TrimSpace(trimmed[len(".undo"):])}
	default:
		return dotCommand{}
	}
}

type lineInput struct {
	prompt        *inputPrompt
	mode          inputMode
	depth         int
	first         bool
	literal       bool // Pasted or recalled text must not become a mode/dot command or approval.
	confirm       bool // Dispatch-time confirmation prompt (Esc denies once; no history).
	prefill       string
	prefillCursor int
	readline      *ReadlineEditor
}

// readInput returns either one complete submission or a mode change. Mode
// commands are recognized only on the first line and never enter history.
func (m inputMode) readInput(ctx context.Context, ed LineEditor, primary, cont string) (text string, switchTo inputMode, err error) {
	input := lineInput{mode: m, prefillCursor: -1}
	text, cmd, err := input.collectWithDot(ctx, ed, primary, cont)
	if err == nil && ctx.Err() == nil && cmd.kind == dotCmdNone {
		input.remember(ed, text)
	}
	if cmd.kind == dotCmdMode {
		switchTo = cmd.mode
	}
	return text, switchTo, err
}

func (input *lineInput) collect(ctx context.Context, ed LineEditor, primary, cont string) (text string, switchTo inputMode, err error) {
	text, cmd, err := input.collectWithDot(ctx, ed, primary, cont)
	if cmd.kind == dotCmdMode {
		switchTo = cmd.mode
	}
	return text, switchTo, err
}

func (input *lineInput) collectWithDot(ctx context.Context, ed LineEditor, primary, cont string) (text string, cmd dotCommand, err error) {
	m := input.mode
	if m != "" || input.prompt != nil || input.confirm || input.prefill != "" {
		ctx = context.WithValue(ctx, lineInputKey{}, input)
	}
	var buf strings.Builder
	for first := true; ; first = false {
		if err := ctx.Err(); err != nil {
			return "", dotCommand{}, err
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
			return "", dotCommand{}, err
		}
		if first {
			if parsed := m.parseDotCommand(input.depth, line); !input.literal && parsed.kind != dotCmdNone {
				return "", parsed, nil
			}
			if strings.TrimSpace(line) == "" {
				return "", dotCommand{}, nil
			}
		} else {
			buf.WriteByte('\n')
		}
		stripped, explicit := console.StripTrailingLineContinuation(line)
		buf.WriteString(stripped)
		if !explicit && (m == aiInput || !console.IsIncompleteJS(buf.String())) {
			break
		}
	}

	return buf.String(), dotCommand{}, nil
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

func (t *TUI) readSubmission(ctx context.Context, depth int) (string, console.InputClassification, error) {
	p, err := t.beginPrompt(ctx, false)
	if err != nil {
		return "", console.InputClassification{}, err
	}
	return t.readPrompt(ctx, p, depth)
}

// readPrompt is shared by the top-level prompt and user.ask replies.
func (t *TUI) readPrompt(ctx context.Context, p *inputPrompt, depth int) (string, console.InputClassification, error) {
	for {
		label := t.actor
		if p.mode != "" {
			label += " [" + string(p.mode) + "]"
		}
		theme := t.renderer.Theme()
		primary := console.FormatPromptForRole(label, depth, true, theme)
		cont := console.FormatContPrompt(label, depth, theme)

		var prefill string
		prefillCursor := -1
		if depth == 0 {
			prefill, prefillCursor = t.takeQueuedDraft()
		}
		input := lineInput{
			mode:          p.mode,
			depth:         depth,
			prompt:        p,
			prefill:       prefill,
			prefillCursor: prefillCursor,
		}
		text, cmd, err := input.collectWithDot(ctx, t.editor, primary, cont)
		code, cls := p.mode.prepare(text)

		t.inputMu.Lock()
		if err := t.promptErrorLocked(ctx, p, err); err != nil {
			t.inputMu.Unlock()
			if depth == 0 && errors.Is(err, errPromptSuperseded) {
				t.restoreQueuedDraftIfEmpty(prefill, prefillCursor)
			}
			return "", console.InputClassification{}, err
		}
		switch cmd.kind {
		case dotCmdNone:
			input.remember(t.editor, text)
			t.inputMu.Unlock()
			if p.mode == aiInput && cls.Kind == console.InputEmpty {
				continue
			}
			return code, cls, nil
		case dotCmdMode:
			next := cmd.mode
			if next == aiInput && !t.cfg.HasModel {
				t.inputMu.Unlock()
				if err := t.consumer.Consume(console.WindowEvent{
					Type:       console.EventSystemNotice,
					FloorDepth: depth,
					Notice:     "未配置模型，无法切换到 AI。当前仍为 JS 模式。",
				}); err != nil {
					return "", console.InputClassification{}, err
				}
			} else {
				t.inputMode, p.mode = next, next
				t.inputMu.Unlock()
			}
		case dotCmdDiff:
			t.inputMu.Unlock()
			if err := t.renderDiffCommand(depth, cmd.target); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdUndo:
			t.inputMu.Unlock()
			if t.cfg.UndoHandler != nil {
				msg, uErr := t.cfg.UndoHandler(ctx, cmd.target)
				notice := msg
				if uErr != nil {
					notice = fmt.Sprintf("undo failed: %v", uErr)
				} else if strings.TrimSpace(notice) == "" {
					notice = "undo completed"
				}
				if err := t.consumer.Consume(console.WindowEvent{
					Type:       console.EventSystemNotice,
					FloorDepth: depth,
					Notice:     notice,
				}); err != nil {
					return "", console.InputClassification{}, err
				}
				continue
			}
			undoCode := "await session.undo()"
			if cmd.target != "" {
				quoted, _ := json.Marshal(cmd.target)
				undoCode = fmt.Sprintf("await session.undo(%s)", string(quoted))
			}
			return undoCode, console.InputClassification{Kind: console.InputCode}, nil
		}
	}
}
