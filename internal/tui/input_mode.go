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
	dotCmdInvite
	dotCmdParticipants
	dotCmdLeave
	dotCmdSubagent
	dotCmdTrace
	dotCmdFailures
	dotCmdReceipts
)

type dotCommand struct {
	kind      dotCommandKind
	mode      inputMode
	target    string
	hasTarget bool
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
	case trimmed == ".to":
		return dotCommand{kind: dotCmdMode, mode: aiInput, target: "", hasTarget: true}
	case strings.HasPrefix(trimmed, ".to "), strings.HasPrefix(trimmed, ".to\t"):
		return dotCommand{kind: dotCmdMode, mode: aiInput, target: strings.TrimSpace(trimmed[len(".to"):]), hasTarget: true}
	case strings.HasPrefix(trimmed, ".mode ai "), strings.HasPrefix(trimmed, ".mode ai\t"):
		return dotCommand{kind: dotCmdMode, mode: aiInput, target: strings.TrimSpace(trimmed[len(".mode ai"):]), hasTarget: true}
	case trimmed == ".diff":
		return dotCommand{kind: dotCmdDiff}
	case strings.HasPrefix(trimmed, ".diff "), strings.HasPrefix(trimmed, ".diff\t"):
		return dotCommand{kind: dotCmdDiff, target: strings.TrimSpace(trimmed[len(".diff"):])}
	case trimmed == ".undo":
		return dotCommand{kind: dotCmdUndo}
	case strings.HasPrefix(trimmed, ".undo "), strings.HasPrefix(trimmed, ".undo\t"):
		return dotCommand{kind: dotCmdUndo, target: strings.TrimSpace(trimmed[len(".undo"):])}
	case trimmed == ".participants":
		return dotCommand{kind: dotCmdParticipants}
	case trimmed == ".invite":
		return dotCommand{kind: dotCmdInvite}
	case strings.HasPrefix(trimmed, ".invite "), strings.HasPrefix(trimmed, ".invite\t"):
		return dotCommand{kind: dotCmdInvite, target: strings.TrimSpace(trimmed[len(".invite"):])}
	case trimmed == ".leave":
		return dotCommand{kind: dotCmdLeave}
	case strings.HasPrefix(trimmed, ".leave "), strings.HasPrefix(trimmed, ".leave\t"):
		return dotCommand{kind: dotCmdLeave, target: strings.TrimSpace(trimmed[len(".leave"):])}
	case trimmed == ".tasks", trimmed == ".subagents", trimmed == ".task", trimmed == ".subagent", trimmed == ".approvals",
		strings.HasPrefix(trimmed, ".task "), strings.HasPrefix(trimmed, ".task\t"),
		strings.HasPrefix(trimmed, ".subagent "), strings.HasPrefix(trimmed, ".subagent\t"),
		trimmed == ".approve", strings.HasPrefix(trimmed, ".approve "), strings.HasPrefix(trimmed, ".approve\t"),
		trimmed == ".deny", strings.HasPrefix(trimmed, ".deny "), strings.HasPrefix(trimmed, ".deny\t"):
		return dotCommand{kind: dotCmdSubagent, target: trimmed}
	}
	// Detail recall commands (.trace / .failures / .receipts) are bare top-level
	// dot commands in JS mode only — never intercept AI questions or pure comments.
	if m == jsInput {
		switch {
		case trimmed == ".trace":
			return dotCommand{kind: dotCmdTrace}
		case strings.HasPrefix(trimmed, ".trace "), strings.HasPrefix(trimmed, ".trace\t"):
			return dotCommand{kind: dotCmdTrace, target: strings.TrimSpace(trimmed[len(".trace"):])}
		case trimmed == ".failures":
			return dotCommand{kind: dotCmdFailures}
		case trimmed == ".receipts":
			return dotCommand{kind: dotCmdReceipts}
		}
	}
	return dotCommand{}
}

type lineInput struct {
	prompt                *inputPrompt
	mode                  inputMode
	recipient             string
	depth                 int
	first                 bool
	literal               bool // Pasted or recalled text must not become a mode/dot command or approval.
	confirm               bool // Dispatch-time confirmation prompt (Esc denies once; no history).
	noHistory             bool // Form/auxiliary prompt (no history or syntax highlighting).
	preserveDraftOnToggle bool
	switchedByToggle      bool
	capturedDraft         string
	capturedCursor        int
	prefill               string
	prefillCursor         int
	readline              *ReadlineEditor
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
			input.readline.addHistoryFor(text, aiInput, input.recipient)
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
	// Nested user.ask prompts (depth > 0) keep their own isolated draft slots so
	// top-level drafts never leak into nested replies and nested replies never
	// leak back into top-level per-mode/per-recipient drafts.
	var nestedDrafts map[string]tuiDraftState
	saveDraftLocked := func(mode inputMode, recipient, text string, cursor int) {
		if depth == 0 {
			t.saveDraftLocked(mode, recipient, text, cursor)
			return
		}
		if mode == "" {
			return
		}
		key := draftSlotKey(mode, recipient)
		if text == "" {
			delete(nestedDrafts, key)
			return
		}
		if nestedDrafts == nil {
			nestedDrafts = make(map[string]tuiDraftState)
		}
		nestedDrafts[key] = tuiDraftState{text: text, cursor: cursor}
	}
	takeDraftLocked := func(mode inputMode, recipient string) (string, int) {
		if depth == 0 {
			return t.takeDraftLocked(mode, recipient)
		}
		if mode == "" || nestedDrafts == nil {
			return "", -1
		}
		key := draftSlotKey(mode, recipient)
		st, ok := nestedDrafts[key]
		if !ok {
			return "", -1
		}
		delete(nestedDrafts, key)
		return st.text, st.cursor
	}

	for {
		t.inputMu.Lock()
		recipient := console.NormalizeRecipient(t.recipient)
		var prefill string
		prefillCursor := -1
		if depth == 0 {
			prefill, prefillCursor = t.takeQueuedDraft()
		}
		if prefill == "" && p.mode != "" {
			prefill, prefillCursor = takeDraftLocked(p.mode, recipient)
		}
		t.inputMu.Unlock()

		theme := t.renderer.Theme()
		var primary, cont string
		if p.mode == "" {
			primary = console.FormatPromptForRole(t.actor, depth, true, theme)
			cont = console.FormatContPrompt(t.actor, depth, theme)
		} else {
			primary = console.FormatActivePrompt(p.mode == aiInput, recipient, depth, theme)
			cont = console.FormatActiveContPrompt(p.mode == aiInput, recipient, depth, theme)
		}

		input := lineInput{
			mode:                  p.mode,
			recipient:             recipient,
			depth:                 depth,
			prompt:                p,
			preserveDraftOnToggle: p.mode != "",
			capturedCursor:        -1,
			prefill:               prefill,
			prefillCursor:         prefillCursor,
		}
		text, cmd, err := input.collectWithDot(ctx, t.editor, primary, cont)
		code, cls := p.mode.prepare(text)

		t.inputMu.Lock()
		if err := t.promptErrorLocked(ctx, p, err); err != nil {
			if errors.Is(err, errPromptSuperseded) && prefill != "" {
				if depth == 0 {
					t.restoreQueuedDraftIfEmpty(prefill, prefillCursor)
				} else if p.mode != "" {
					saveDraftLocked(p.mode, recipient, prefill, prefillCursor)
				}
			}
			t.inputMu.Unlock()
			return "", console.InputClassification{}, err
		}
		switch cmd.kind {
		case dotCmdNone:
			if p.mode == aiInput && cls.Kind != console.InputEmpty {
				curRecipient := console.NormalizeRecipient(t.recipient)
				mentionTarget, mentionBody, hasMention := "", "", false
				if rawTarget, rawBody, okRaw := parseTUIAtMentionRaw(text); okRaw {
					// Check registered/departed participants BEFORE applying JSDoc ignore list
					// so an invited participant named e.g. "note" or "type" is never rerouted (#463).
					validTarget, targetReason := t.validateRecipientLocked(rawTarget)
					knownParticipant := validTarget || strings.Contains(targetReason, "已退出") || strings.Contains(targetReason, "离线")
					if knownParticipant {
						mentionTarget, mentionBody, hasMention = rawTarget, rawBody, true
					} else if !ignoredTUIAtMentionTags[strings.ToLower(rawTarget)] && t.hasInvitedSecondParticipantLocked() {
						// In multi-participant windows, unknown @name fails clearly without misrouting.
						// In single-Agent windows with no 2nd participant, treat as ordinary AI text (#463).
						mentionTarget, mentionBody, hasMention = rawTarget, rawBody, true
					}
				}
				if hasMention {
					if strings.TrimSpace(mentionBody) == "" {
						saveDraftLocked(aiInput, curRecipient, text, input.capturedCursor)
						t.inputMu.Unlock()
						if err := t.consumer.Consume(console.WindowEvent{
							Type:       console.EventSystemNotice,
							FloorDepth: depth,
							Notice:     fmt.Sprintf("@%s 需要附带提问内容，未自动改投其他收件人，草稿已保留。", mentionTarget),
						}); err != nil {
							return "", console.InputClassification{}, err
						}
						continue
					}
					if ok, reason := t.validateRecipientLocked(mentionTarget); !ok {
						// Single-turn @<name> MUST NEVER misroute to default recipient!
						saveDraftLocked(aiInput, curRecipient, text, input.capturedCursor)
						t.inputMu.Unlock()
						if err := t.consumer.Consume(console.WindowEvent{
							Type:       console.EventSystemNotice,
							FloorDepth: depth,
							Notice:     fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", mentionTarget, reason),
						}); err != nil {
							return "", console.InputClassification{}, err
						}
						continue
					}
					// Valid single-turn @<name> keeps t.recipient (default recipient) untouched!
				} else if ok, reason := t.validateRecipientLocked(curRecipient); !ok {
					// Never silently reroute to another recipient; keep draft + cursor intact.
					saveDraftLocked(aiInput, curRecipient, text, input.capturedCursor)
					t.inputMu.Unlock()
					if err := t.consumer.Consume(console.WindowEvent{
						Type:       console.EventSystemNotice,
						FloorDepth: depth,
						Notice:     fmt.Sprintf("收件人 %s 当前不可用（%s），未自动改投其他收件人，草稿已保留。", curRecipient, reason),
					}); err != nil {
						return "", console.InputClassification{}, err
					}
					continue
				} else if pc := t.participantController(); pc != nil {
					_ = pc.SetDefaultRecipient(curRecipient)
				}
			}
			input.remember(t.editor, text)
			t.inputMu.Unlock()
			if p.mode == aiInput && cls.Kind == console.InputEmpty {
				continue
			}
			return code, cls, nil
		case dotCmdMode:
			prevMode := p.mode
			prevRecipient := console.NormalizeRecipient(t.recipient)
			if input.switchedByToggle {
				saveDraftLocked(prevMode, prevRecipient, input.capturedDraft, input.capturedCursor)
			}
			nextMode := cmd.mode
			nextRecipient := prevRecipient
			if cmd.hasTarget {
				nextRecipient = strings.TrimSpace(cmd.target)
			}
			if nextMode == aiInput {
				if ok, reason := t.validateRecipientLocked(nextRecipient); !ok {
					t.inputMu.Unlock()
					notice := "未配置模型，无法切换到 AI。当前仍为 JS 模式。"
					if t.cfg.HasModel || cmd.hasTarget {
						label := nextRecipient
						if label == "" {
							label = "(空)"
						}
						notice = fmt.Sprintf("收件人 %s 不可用（%s），未自动改投其他收件人，草稿已保留。", label, reason)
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
			}
			t.inputMode, p.mode = nextMode, nextMode
			if cmd.hasTarget && depth == 0 {
				t.recipient = nextRecipient
				if pc := t.participantController(); pc != nil {
					_ = pc.SetDefaultRecipient(nextRecipient)
				}
			}
			t.inputMu.Unlock()
		case dotCmdInvite:
			t.inputMu.Unlock()
			if err := t.handleInviteCommand(depth, cmd.target); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdParticipants:
			t.inputMu.Unlock()
			if err := t.handleParticipantsCommand(depth); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdLeave:
			t.inputMu.Unlock()
			if err := t.handleLeaveCommand(depth, cmd.target); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdSubagent:
			t.inputMu.Unlock()
			if _, err := t.tryHandleSubagentCommand(cmd.target); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdDiff:
			t.inputMu.Unlock()
			if err := t.renderDiffCommand(depth, cmd.target); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdTrace:
			t.inputMu.Unlock()
			if err := t.RecallTrace(cmd.target, depth); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdFailures:
			t.inputMu.Unlock()
			if err := t.RecallFailures(depth); err != nil {
				return "", console.InputClassification{}, err
			}
		case dotCmdReceipts:
			t.inputMu.Unlock()
			if err := t.RecallReceipts(depth); err != nil {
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
